package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/itsankoff/incident-copilot/internal/action"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// Step is one step of a Plan, as the Control plane sends it.
type Step struct {
	Incident int64           `json:"incident"`
	Plan     string          `json:"plan"`
	Action   string          `json:"action"`
	Target   signal.Target   `json:"target"`
	Args     json.RawMessage `json:"args"`
	// TargetVersion is the version the Target must still have: the one the
	// approval pinned, or the one the Plan's previous step left.
	TargetVersion string `json:"targetVersion"`
}

// Outcome is how a step ended.
type Outcome string

const (
	Succeeded Outcome = "succeeded" // applied, and its mechanical check passed
	Failed    Outcome = "failed"    // the write was attempted: the Target may have changed
	Aborted   Outcome = "aborted"   // the Target changed, or a precondition failed: nothing was written
	Rejected  Outcome = "rejected"  // invalid, or its intent could not be audited: nothing was tried
)

// Result is what a step's sender gets back.
type Result struct {
	Outcome Outcome `json:"outcome"`
	Reason  string  `json:"reason,omitempty"` // set unless it succeeded
	// TargetVersion is the version the step left, once applied.
	TargetVersion string `json:"targetVersion,omitempty"`
}

// ErrTargetChanged means the Target no longer has the version expected of it.
var ErrTargetChanged = errors.New("Target changed") //nolint:staticcheck // Target is a domain term

// Action is one Action the Executor can run. Platform packages implement it.
type Action interface {
	Declaration() action.Declaration
	// Prepare reads the Target's fresh state and checks the preconditions. It
	// writes nothing. It fails with ErrTargetChanged when version is set and
	// is not the Target's.
	Prepare(ctx context.Context, t signal.Target, args json.RawMessage, version string) (Change, error)
}

// Change is an Action worked out against one version of its Target.
type Change interface {
	// Preview is the before and after of what Apply would change.
	Preview(ctx context.Context) (action.Preview, error)
	// Apply makes the change and returns the version it left. It fails with
	// ErrTargetChanged, writing nothing, if the Target has moved on since
	// Prepare.
	Apply(ctx context.Context) (version string, err error)
	// Check is the Action's mechanical check. It waits until the check passes,
	// cannot pass any more, or ctx ends.
	Check(ctx context.Context) error
}

// Audit is the Executor's own write-ahead chain; *audit.Log implements it.
type Audit interface {
	// Append returns once the entry is synced to disk.
	Append(t time.Time, typ string, incident int64, data any) error
}

// Steps previews and runs single steps in one Location. It keeps no state
// between calls (ADR 0003 D6).
type Steps struct {
	location string
	actions  []Action
	audit    Audit
	now      func() time.Time
}

func NewSteps(location string, actions []Action, log Audit, now func() time.Time) *Steps {
	return &Steps{location, actions, log, now}
}

// Catalog is the declaration of every Action that Run can run.
func (s *Steps) Catalog() []action.Declaration {
	out := make([]action.Declaration, len(s.actions))
	for i, a := range s.actions {
		out[i] = a.Declaration()
	}
	return out
}

// Preview works out what st would change on its Target now, and writes
// nothing. It ignores st's Incident, Plan, and TargetVersion: there is no
// approved Plan yet.
func (s *Steps) Preview(ctx context.Context, st Step) (action.Preview, error) {
	a, err := s.validate(st)
	if err != nil {
		return action.Preview{}, err
	}
	c, err := a.Prepare(ctx, st.Target, st.Args, "")
	if err != nil {
		return action.Preview{}, err
	}
	return c.Preview(ctx)
}

// validate checks st against its Action's declaration.
func (s *Steps) validate(st Step) (Action, error) {
	i := slices.IndexFunc(s.actions, func(a Action) bool { return a.Declaration().Name == st.Action })
	if i < 0 {
		return nil, fmt.Errorf("this Executor offers no Action %q", st.Action)
	}
	d := s.actions[i].Declaration()
	if st.Target.Location != s.location {
		return nil, fmt.Errorf("the Target is in Location %q, and this Executor serves %q", st.Target.Location, s.location)
	}
	if !d.Accepts(st.Target.Kind) {
		return nil, fmt.Errorf("%s does not accept a Target of kind %q", d.Name, st.Target.Kind)
	}
	var errs []error
	for _, reason := range d.CheckArgs(st.Args) {
		errs = append(errs, errors.New(reason))
	}
	return s.actions[i], errors.Join(errs...)
}

// stepEntry is the data of a step's audit entries. The Plan id, with the
// entry's Incident, joins them to the Control plane's chain (ADR 0003 D8).
type stepEntry struct {
	Plan          string          `json:"plan"`
	Action        string          `json:"action"`
	Target        signal.Target   `json:"target"`
	Args          json.RawMessage `json:"args"`
	TargetVersion string          `json:"targetVersion"` // the version expected
	Result        *Result         `json:"result,omitempty"`
}

// Run runs one step: validate, audit the intent, check the Target version and
// preconditions on fresh state, apply, run the mechanical check, audit the
// result. It never retries and never undoes. If the intent cannot be written,
// nothing runs (ADR 0003 invariant 6).
func (s *Steps) Run(ctx context.Context, st Step) Result {
	a, err := s.validate(st)
	switch {
	case err != nil:
	case st.Incident <= 0 || st.Plan == "":
		err = errors.New("the step names no Incident or no Plan")
	case st.TargetVersion == "":
		err = errors.New("the step carries no expected Target version")
	}
	if err != nil {
		return result(Rejected, "", err)
	}

	entry := stepEntry{Plan: st.Plan, Action: st.Action, Target: st.Target, Args: st.Args, TargetVersion: st.TargetVersion}
	if err := s.audit.Append(s.now(), "step.intent", st.Incident, entry); err != nil {
		return result(Rejected, "", fmt.Errorf("the audit intent could not be written, so the Action did not run: %w", err))
	}
	res := s.apply(ctx, a, st)
	entry.Result = &res
	if err := s.audit.Append(s.now(), "step.result", st.Incident, entry); err != nil {
		// Not a success: the chain holds an intent with no result.
		why := fmt.Errorf("the step ended %s, but its audit result could not be written: %w", res.Outcome, err)
		if res.Reason != "" {
			why = fmt.Errorf("%w (%s)", why, res.Reason)
		}
		if res.Outcome == Succeeded {
			res.Outcome = Failed
		}
		return result(res.Outcome, res.TargetVersion, why)
	}
	return res
}

func (s *Steps) apply(ctx context.Context, a Action, st Step) Result {
	c, err := a.Prepare(ctx, st.Target, st.Args, st.TargetVersion)
	if err != nil {
		return result(Aborted, "", err)
	}
	version, err := c.Apply(ctx)
	if errors.Is(err, ErrTargetChanged) {
		return result(Aborted, "", err)
	}
	if err != nil {
		return result(Failed, "", fmt.Errorf("apply: %w", err))
	}
	d := a.Declaration()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(d.CheckTimeoutSeconds)*time.Second)
	defer cancel()
	if err := c.Check(ctx); err != nil {
		return result(Failed, version, fmt.Errorf("applied, but the check %s did not pass: %w", d.Check, err))
	}
	return Result{Outcome: Succeeded, TargetVersion: version}
}

// result redacts why, which can quote a platform's error text and leaves the
// Location.
func result(o Outcome, version string, why error) Result {
	return Result{Outcome: o, Reason: redact.String(why.Error()), TargetVersion: version}
}
