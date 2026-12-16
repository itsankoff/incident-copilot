package controlplane

import (
	"fmt"
	"slices"
	"time"
)

// RCA is the root-cause analysis (ADR 0002 D7). Every field is made of
// Claims.
type RCA struct {
	Summary        []Claim        `json:"summary"`
	StartedAt      StartedAt      `json:"started_at"`
	IntroducedBy   IntroducedBy   `json:"introduced_by"`
	Impact         []Claim        `json:"impact"`
	Confidence     Confidence     `json:"confidence"`
	EvidenceLedger EvidenceLedger `json:"evidence_ledger"`
	Gaps           []Claim        `json:"gaps"`
}

// StartedAt is when the problem began, or "" when that is not known.
type StartedAt struct {
	At     string  `json:"at"` // RFC 3339
	Claims []Claim `json:"claims"`
}

// ChangeType is the kind of change an IntroducedBy names.
type ChangeType string

const (
	RolloutRevision ChangeType = "rollout_revision"
	Commit          ChangeType = "commit"
	ConfigDiff      ChangeType = "config_diff"
	Image           ChangeType = "image"
	NoneFound       ChangeType = "none_found" // looked, and found no change that explains it
)

var changeTypes = []ChangeType{RolloutRevision, Commit, ConfigDiff, Image, NoneFound}

// IntroducedBy is the change that introduced the problem. Its Target is the
// workload the change was made to, in the Incident's Location, when that is
// not the Incident's own Target; naming one never changes the Incident's
// Target.
type IntroducedBy struct {
	Type   ChangeType    `json:"type"`
	Ref    string        `json:"ref"` // the revision, commit, diff, or image; "" for none_found
	Target *ChangeTarget `json:"target,omitempty"`
	Claims []Claim       `json:"claims"`
}

type ChangeTarget struct {
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

func (t ChangeTarget) String() string {
	if t.Namespace == "" {
		return t.Kind + "/" + t.Name
	}
	return t.Namespace + "/" + t.Kind + "/" + t.Name
}

type Confidence struct {
	Level  string  `json:"level"` // low, medium, or high
	Claims []Claim `json:"claims"`
}

// EvidenceLedger sorts what the investigation looked at.
type EvidenceLedger struct {
	Affected           []Claim `json:"affected"`
	CheckedHealthy     []Claim `json:"checked_healthy"`
	ChangedOtherReason []Claim `json:"changed_other_reason"`
	NotChecked         []Claim `json:"not_checked"`
}

type ClaimKind string

const (
	Observed ClaimKind = "observed" // cites Evidence refs by call id
	Inferred ClaimKind = "inferred" // cites other Claims by id
	// Recorded is a fact the Control plane states itself, such as a budget
	// running out. It cites nothing and is never the model's.
	Recorded ClaimKind = "recorded"
)

type Claim struct {
	ID        string    `json:"id"`
	Statement string    `json:"statement"`
	Kind      ClaimKind `json:"kind"`
	Cites     []string  `json:"cites"`
}

// section is one place in an RCA that holds Claims, by its schema name.
type section struct {
	name   string
	claims []Claim
	// absence holds Claims that say what is not known, such as what was not
	// checked: such a Claim may cite nothing, or cite a failed Evidence query
	// as the attempt that failed.
	absence bool
}

// sections are r's Claims in the order the ticket shows them.
func (r *RCA) sections() []section {
	l := r.EvidenceLedger
	return []section{
		{"summary", r.Summary, false},
		{"started_at", r.StartedAt.Claims, false},
		{"introduced_by", r.IntroducedBy.Claims, false},
		{"impact", r.Impact, false},
		{"confidence", r.Confidence.Claims, false},
		{"evidence_ledger.affected", l.Affected, false},
		{"evidence_ledger.checked_healthy", l.CheckedHealthy, false},
		{"evidence_ledger.changed_other_reason", l.ChangedOtherReason, false},
		{"evidence_ledger.not_checked", l.NotChecked, true},
		{"gaps", r.Gaps, true},
	}
}

// claims is every Claim of r, in section order, repeats included.
func (r *RCA) claims() []Claim {
	var out []Claim
	for _, s := range r.sections() {
		out = append(out, s.claims...)
	}
	return out
}

// gateFailure is one reason an RCA fails Gate 1. Claim is empty when the
// reason belongs to a field rather than to one Claim.
type gateFailure struct {
	Claim  string `json:"claim"`
	Reason string `json:"reason"`
	of     string // claimKey of the failing Claim; "" for a field
}

// claimKey tells Claims apart by everything they say, since a model's ids may
// be missing or reused.
func claimKey(c Claim) string { return fmt.Sprintf("%q", []any{c.ID, c.Statement, c.Kind, c.Cites}) }

// grounded is the ids of r's Claims that rest on Evidence: an observed Claim
// citing a successful query, or an inferred Claim that leads to one. ok says
// which of this Incident's queries succeeded. The ids in bad neither count nor
// carry others.
func (r *RCA) grounded(ok, bad map[string]bool) map[string]bool {
	out := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for _, c := range r.claims() {
			var rests map[string]bool
			switch c.Kind {
			case Observed:
				rests = ok
			case Inferred:
				rests = out
			}
			if c.ID != "" && !bad[c.ID] && !out[c.ID] && slices.ContainsFunc(c.Cites, func(id string) bool { return rests[id] }) {
				out[c.ID], grew = true, true
			}
		}
	}
	return out
}

// gate1 is Gate 1 on an RCA (ADR 0003 D4): every field has its required
// shape, every cited Evidence ref is a query of this Incident that succeeded,
// and every inferred Claim cites existing Claims and leads to Evidence through
// Claims that pass. Claims that say what is not known may cite nothing or a
// failed query. A nil RCA has nothing to check.
func gate1(r *RCA, ledger []ledgerEntry) []gateFailure {
	if r == nil {
		return nil
	}
	ok := map[string]bool{}
	for _, e := range ledger {
		ok[e.Ref.CallID] = e.OK
	}
	ids := map[string]Claim{}
	for _, c := range r.claims() {
		if _, dup := ids[c.ID]; !dup {
			ids[c.ID] = c
		}
	}

	var out []gateFailure
	bad := map[string]bool{} // ids of the failing Claims
	fail := func(c Claim, format string, args ...any) {
		bad[c.ID] = true
		out = append(out, gateFailure{c.ID, fmt.Sprintf(format, args...), claimKey(c)})
	}
	field := func(format string, args ...any) {
		out = append(out, gateFailure{Reason: fmt.Sprintf(format, args...)})
	}
	checked, reused := map[string]bool{}, map[string]bool{}
	for _, s := range r.sections() {
		for _, c := range s.claims {
			// A claim repeated as is (say, under both summary and confidence)
			// is one claim, checked once.
			if checked[claimKey(c)] {
				continue
			}
			checked[claimKey(c)] = true
			if first := ids[c.ID]; claimKey(first) != claimKey(c) {
				if !reused[c.ID] {
					reused[c.ID] = true
					fail(first, "claim id %q names two different claims", c.ID)
				}
				fail(c, "claim id %q names two different claims", c.ID)
			}
			if c.ID == "" {
				fail(c, "has no id")
			}
			if len(c.Cites) == 0 && !s.absence {
				fail(c, "cites nothing")
			}
			for _, id := range c.Cites {
				switch c.Kind {
				case Observed:
					succeeded, known := ok[id]
					switch {
					case !known:
						fail(c, "cites %s, which is not an Evidence query of this Incident", id)
					case !succeeded && !s.absence:
						fail(c, "cites %s, whose Evidence query failed", id)
					}
				case Inferred:
					if _, exists := ids[id]; !exists || id == c.ID {
						fail(c, "cites %s, which is not another claim", id)
					}
				}
			}
			if c.Kind != Observed && c.Kind != Inferred {
				fail(c, "kind %q is neither observed nor inferred", c.Kind)
			}
		}
	}
	grounded := r.grounded(ok, bad)
	for _, s := range r.sections() {
		for _, c := range s.claims {
			if c.Kind == Inferred && !s.absence && !grounded[c.ID] && !bad[c.ID] {
				fail(c, "follows from no passing claim read from Evidence")
			}
		}
	}

	if len(r.Summary) == 0 {
		field("summary has no claims")
	}
	if at := r.StartedAt.At; at != "" {
		if _, err := time.Parse(time.RFC3339, at); err != nil {
			field("started_at %q is not an RFC 3339 time", at)
		}
		if len(r.StartedAt.Claims) == 0 {
			field("started_at gives a time but no claims")
		}
	}
	switch ib := r.IntroducedBy; {
	case !slices.Contains(changeTypes, ib.Type):
		field("introduced_by type %q is not one of %v", ib.Type, changeTypes)
	case ib.Type == NoneFound:
		if ib.Ref != "" || ib.Target != nil {
			field("introduced_by is none_found but names a change")
		}
		if len(ib.Claims) == 0 {
			field("introduced_by is none_found with no claims")
		}
	default:
		if ib.Ref == "" {
			field("introduced_by names a %s with no ref", ib.Type)
		}
		if len(ib.Claims) == 0 {
			field("introduced_by names a %s with no claims", ib.Type)
		}
		if t := ib.Target; t != nil && (t.Kind == "" || t.Name == "") {
			field("introduced_by target needs a kind and a name")
		}
	}
	if len(r.Impact) == 0 {
		field("impact has no claims")
	}
	if l := r.EvidenceLedger; len(l.Affected)+len(l.CheckedHealthy)+len(l.ChangedOtherReason)+len(l.NotChecked) == 0 {
		field("evidence_ledger has no claims")
	}
	if len(r.Confidence.Claims) == 0 {
		field("confidence has no claims")
	}
	switch r.Confidence.Level {
	case "low", "medium", "high":
	default:
		field("confidence level %q is not low, medium, or high", r.Confidence.Level)
	}
	return out
}
