package controlplane

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/triage"
)

// PromptVersion names the RCA loop's prompts and tools. Change it whenever
// they change, so investigations stay comparable.
const PromptVersion = "rca-v3"

// Budget bounds one investigation. Running out still writes an RCA.
type Budget struct {
	Steps  int           // LLM requests
	Tokens int           // input plus output, over all requests
	Time   time.Duration // wall clock
}

// Investigator runs the RCA loop for an Incident and writes its RCA into the
// Incident's ticket (ADR 0002 D7), then runs the remediation loop and writes
// its Advice there too (ADR 0002 D8).
type Investigator struct {
	llm      llm.Client
	model    string // configured; a router may answer with another
	budget   Budget // for each loop
	evidence *Evidence
	rem      Remediation
	tickets  Ticketing
	audit    *audit.Log
	logger   *slog.Logger // milestones, with names and counts only
	now      func() time.Time
}

func NewInvestigator(c llm.Client, model string, b Budget, ev *Evidence, rem Remediation, tickets Ticketing, log *audit.Log, logger *slog.Logger, now func() time.Time) *Investigator {
	return &Investigator{llm: c, model: model, budget: b, evidence: ev, rem: rem, tickets: tickets, audit: log, logger: logger, now: now}
}

const submitTool = "submit_rca"

// noArgs is the schema of a tool that takes no arguments: the Evidence tools
// always read the Incident's Target over the default window.
var noArgs = json.RawMessage(`{"type":"object","properties":{}}`)

var evidenceTools = []llm.ToolSpec{
	{Name: "workload_state", Description: "The Target's spec, status, conditions, and owned pods.", Parameters: noArgs},
	{Name: "events", Description: "Kubernetes events for the Target and its pods over the last hour.", Parameters: noArgs},
}

var claimSchema = `{"type":"object","required":["id","statement","kind","cites"],"properties":{` +
	`"id":{"type":"string"},"statement":{"type":"string"},"kind":{"type":"string","enum":["observed","inferred"]},` +
	`"cites":{"type":"array","items":{"type":"string"},"description":"observed: Evidence ref callIds; inferred: ids of other claims"}}}`

func claimsSchema(description string) string {
	return `{"type":"array","description":"` + description + `","items":` + claimSchema + `}`
}

var submitSpec = llm.ToolSpec{
	Name:        submitTool,
	Description: "Submit the root-cause analysis. This ends the investigation.",
	Parameters: json.RawMessage(`{"type":"object","required":["summary","started_at","introduced_by","impact","confidence","evidence_ledger","gaps"],"properties":{` +
		`"summary":` + claimsSchema("what is wrong and why") + `,` +
		`"started_at":{"type":"object","required":["at","claims"],"properties":{` +
		`"at":{"type":"string","description":"RFC 3339 time the problem began, or empty when not known"},"claims":` + claimsSchema("why it began then") + `}},` +
		`"introduced_by":{"type":"object","required":["type","ref","claims"],"properties":{` +
		`"type":{"type":"string","enum":["rollout_revision","commit","config_diff","image","none_found"]},` +
		`"ref":{"type":"string","description":"the revision, commit, config diff, or image; empty for none_found"},` +
		`"target":{"type":"object","description":"the workload the change was made to, only when it is not the Incident's Target","required":["kind","name"],"properties":{` +
		`"namespace":{"type":"string"},"kind":{"type":"string"},"name":{"type":"string"}}},` +
		`"claims":` + claimsSchema("why this change introduced the problem, or what was checked when none_found") + `}},` +
		`"impact":` + claimsSchema("who and what is affected, and how") + `,` +
		`"confidence":{"type":"object","required":["level","claims"],"properties":{` +
		`"level":{"type":"string","enum":["low","medium","high"]},"claims":` + claimsSchema("why this level") + `}},` +
		`"evidence_ledger":{"type":"object","required":["affected","checked_healthy","changed_other_reason","not_checked"],"properties":{` +
		`"affected":` + claimsSchema("what is affected") + `,` +
		`"checked_healthy":` + claimsSchema("what was checked and is healthy") + `,` +
		`"changed_other_reason":` + claimsSchema("what changed, but for another reason") + `,` +
		`"not_checked":` + claimsSchema("what was not checked; may cite nothing, or the failed query") + `}},` +
		`"gaps":` + claimsSchema("what is not known and why; may cite nothing, or the failed query") + `}}`),
}

// systemPrompt lives in a file named for PromptVersion (CONTRIBUTING.md).
//
//go:embed prompts/rca-v3.txt
var systemPrompt string

// repairPrompt goes back to the model with the failures when its first RCA
// fails Gate 1.
//
//go:embed prompts/rca-v3-repair.txt
var repairPrompt string

// finalPrompt opens the last turn a budget allows, when only submit_rca is
// offered.
//
//go:embed prompts/rca-v3-final.txt
var finalPrompt string

// incidentBrief is all the model learns about the Incident: identifiers only,
// never Alert annotations (ADR 0003 D4). The source link is redacted before it
// is encoded, because encoding hides a pre-signed URL's parameters from the
// pass over the whole request.
func incidentBrief(inc triage.Incident) string {
	type sig struct {
		Name     string    `json:"name"`
		Severity string    `json:"severity"`
		StartsAt time.Time `json:"startsAt"`
		Source   string    `json:"source"`
		Link     string    `json:"link,omitempty"`
	}
	brief := struct {
		Target  any   `json:"target"`
		Signals []sig `json:"signals"`
	}{Target: inc.Target}
	for _, m := range inc.Members {
		brief.Signals = append(brief.Signals, sig{m.Name, string(m.Severity), m.StartsAt.UTC(), m.Source.Kind + "/" + m.Source.Instance, redact.String(m.Link)})
	}
	b, _ := json.Marshal(brief) // strings and times always marshal
	return "Investigate this Incident:\n" + string(b)
}

// ledgerEntry is one Evidence query this investigation made. Each was audited
// under the Incident before the model saw its ref, so the ledger is this
// Incident's share of the audit log.
type ledgerEntry struct {
	Ref  evidence.Ref
	Tool string
	OK   bool
}

// loopSpec is one LLM loop: its prompt, the tool that ends it, and how a
// submission is read.
type loopSpec struct {
	promptVersion string
	system, brief string
	submit        llm.ToolSpec
	submission    string // what the model submits, such as RCA
	milestone     string // the loop's name in the milestone log: investigation or remediation
	nudge         string // sent when the model answers without a tool call
	// accept reads a submission's arguments. An error goes back to the model,
	// which may submit again.
	accept func(arguments string) error
	// check, when set, runs on each accepted submission with the Evidence
	// queries so far; last says no turn follows. Non-empty feedback goes back
	// to the model instead of ending the loop; an error is an audit failure.
	check func(ledger []ledgerEntry, last bool) (feedback string, err error)
	// final, when set, reserves the last turn each budget allows: it is sent
	// to the model, and only the submit tool is offered.
	final string
}

// loopRun is what a loop leaves behind.
type loopRun struct {
	submitted bool // false when a budget or an error ended it first
	ledger    []ledgerEntry
	stopped   string
	exhausted string   // the budget that ran out: steps, tokens, or time
	models    []string // the model that answered each request
	steps     int
	tokens    int
}

// investigation is what the RCA loop leaves behind.
type investigation struct {
	rca      *RCA          // the model's last RCA; nil when none came before a budget or an error ended the loop
	failures []gateFailure // Gate 1 on rca
	attempts int           // RCAs Gate 1 checked: 2 after a repair
	loopRun
}

// cut reports whether a budget or an error cut the investigation short, even
// if the model still submitted on its last turn.
func (inv investigation) cut() bool { return !inv.submitted || inv.exhausted != "" }

// Run investigates inc, runs Gate 1 on the answer, and comments the RCA on
// inc's ticket. When ctx is cancelled, because the Incident closed, it stops,
// audits the cause, and writes nothing to the ticket. It returns only audit
// and ticketing failures.
func (v *Investigator) Run(ctx context.Context, inc triage.Incident) error {
	start := v.now()
	if inc.Target == nil {
		// The Evidence tools read a Target; with none there is nothing to read.
		const reason = "the Incident has no Target"
		if err := v.audit.Append(start, "investigation.skipped", inc.ID, map[string]string{"reason": reason}); err != nil {
			return err
		}
		v.logger.Info("investigation.skipped", "incident", inc.ID, "reason", reason)
		return v.advise(ctx, inc, nil, nil, "")
	}
	if err := v.audit.Append(start, "investigation.started", inc.ID, map[string]any{
		"model": v.model, "promptVersion": PromptVersion, "budget": v.budget,
		"tools": toolNames(evidenceTools),
	}); err != nil {
		return err
	}
	v.logger.Info("investigation.started", "incident", inc.ID, "model", v.model,
		slog.Group("budget", "steps", v.budget.Steps, "tokens", v.budget.Tokens, "time", v.budget.Time.String()))
	var inv investigation
	var err error
	inv.loopRun, err = v.loop(ctx, inc, loopSpec{
		promptVersion: PromptVersion, system: systemPrompt, brief: incidentBrief(inc), submit: submitSpec, submission: "RCA",
		milestone: "investigation",
		nudge:     "Call submit_rca with your root-cause analysis.",
		final:     strings.TrimSpace(finalPrompt),
		accept: func(arguments string) error {
			var r RCA
			if err := json.Unmarshal([]byte(arguments), &r); err != nil {
				return err
			}
			inv.rca = &r
			return nil
		},
		// Gate 1 runs on every RCA. The first that fails goes back to the
		// model once with the failures (ADR 0003 D4); the second stands.
		check: func(ledger []ledgerEntry, last bool) (string, error) {
			inv.attempts++
			inv.failures = gate1(inv.rca, ledger)
			repair := len(inv.failures) > 0 && inv.attempts == 1 && !last
			if err := v.audit.Append(v.now(), "gate1.rca", inc.ID, map[string]any{
				"attempt": inv.attempts, "passed": len(inv.failures) == 0, "failures": inv.failures, "rca": inv.rca, "repair": repair,
			}); err != nil {
				return "", err
			}
			if !repair {
				return "", nil
			}
			v.logger.Info("rca.repair", "incident", inc.ID, "failures", len(inv.failures))
			return repairFeedback(inv.failures), nil
		},
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return v.cancelled(inc, inv, context.Cause(ctx).Error())
	}
	// There is always an RCA (ADR 0002 D7): when the investigation was cut
	// short, the ticket shows what was gathered, with the stop in gaps.
	shown, from := inv.rca, "model"
	if inv.cut() {
		what := "before the model submitted an RCA"
		switch {
		case inv.submitted:
			what = "early, and the model submitted its RCA on the last turn"
		case inv.rca != nil:
			what = "before the model repaired its RCA"
		}
		shown = withStop(inv.rca, what, inv.stopped)
		if inv.rca == nil {
			from = "control plane"
		}
	}
	conf := confidence(inv)
	if err := v.audit.Append(v.now(), "rca.final", inc.ID, map[string]any{
		"from": from, "attempts": inv.attempts, "passed": inv.rca != nil && len(inv.failures) == 0,
		"rca": shown, "confidence": conf, "exhausted": inv.exhausted,
	}); err != nil {
		return err
	}
	if err := v.audit.Append(v.now(), "investigation.finished", inc.ID, map[string]any{
		"model": v.model, "answeredBy": inv.models, "promptVersion": PromptVersion,
		"stopped": inv.stopped, "exhausted": inv.exhausted, "steps": inv.steps, "tokens": inv.tokens,
	}); err != nil {
		return err
	}
	msg, outcome := "investigation.finished", []any{"incident", inc.ID, "confidence", conf,
		"steps", inv.steps, "duration", v.now().Sub(start).Round(time.Millisecond).String()}
	if inv.exhausted != "" {
		msg, outcome = "investigation.exhausted", append(outcome, "budget", inv.exhausted)
	}
	v.logger.Info(msg, outcome...)
	// The ticket's state wins: an RCA is never posted on a closed ticket.
	closed, reason, err := v.tickets.State(ctx, inc.TicketRef)
	if err == nil && closed {
		return v.cancelled(inc, inv, fmt.Sprintf("ticket %s was closed by a human (%s) before the RCA was posted", inc.TicketRef, reason))
	}
	if err == nil {
		err = v.tickets.Comment(ctx, inc.TicketRef, v.render(inc, inv, shown, conf))
	}
	if err != nil {
		if ctx.Err() != nil {
			return v.cancelled(inc, inv, context.Cause(ctx).Error())
		}
		return err
	}
	if err := v.audit.Append(v.now(), "ticket.commented", inc.ID, map[string]string{"ref": inc.TicketRef, "kind": "rca"}); err != nil {
		return err
	}
	v.logger.Info("rca.posted", "incident", inc.ID, "ref", inc.TicketRef)
	// Advice is drafted only from the model's RCA, never from the Control
	// plane's account of a loop that produced none.
	if inv.rca == nil {
		shown = nil
	}
	return v.advise(ctx, inc, shown, inv.ledger, conf)
}

// repairFeedback is what the model reads back when its RCA fails Gate 1 the
// first time.
func repairFeedback(failures []gateFailure) string {
	b, _ := json.Marshal(map[string]any{"error": strings.TrimSpace(repairPrompt), "gate1": failures}) // strings only
	return string(b)
}

// withStop is r, or an RCA with nothing from the model when r is nil, with
// when and why the investigation stopped recorded in its gaps.
func withStop(r *RCA, when, stopped string) *RCA {
	var out RCA
	if r != nil {
		out = *r
		out.Gaps = slices.Clone(r.Gaps)
	}
	id := "stopped"
	for n := 2; slices.ContainsFunc(out.claims(), func(c Claim) bool { return c.ID == id }); n++ {
		id = fmt.Sprintf("stopped-%d", n)
	}
	out.Gaps = append(out.Gaps, Claim{ID: id, Kind: Recorded,
		Statement: fmt.Sprintf("The investigation stopped %s: %s.", when, stopped)})
	return &out
}

// cancelled records that inc's investigation stopped, for reason, before
// its RCA was posted.
func (v *Investigator) cancelled(inc triage.Incident, inv investigation, reason string) error {
	if err := v.audit.Append(v.now(), "investigation.cancelled", inc.ID, map[string]any{
		"reason": reason, "steps": inv.steps, "tokens": inv.tokens,
	}); err != nil {
		return err
	}
	v.logger.Info("investigation.cancelled", "incident", inc.ID, "reason", reason, "steps", inv.steps)
	return nil
}

// loop talks to the model until it makes an accepted submission or a budget
// runs out. It returns an error only when the audit log cannot be written.
func (v *Investigator) loop(ctx context.Context, inc triage.Incident, spec loopSpec) (loopRun, error) {
	ctx, cancel := context.WithTimeout(ctx, v.budget.Time)
	defer cancel()
	var inv loopRun
	msgs := []llm.Message{{Role: llm.System, Content: spec.system}, {Role: llm.User, Content: spec.brief}}
	all := append(slices.Clone(evidenceTools), spec.submit)
	// Turns before the last one run under working, which keeps the end of the
	// time budget for that last one.
	working := ctx
	if spec.final != "" {
		var stop context.CancelFunc
		working, stop = context.WithTimeout(ctx, v.budget.Time*4/5)
		defer stop()
	}
	outOfTime := func() bool { return ctx.Err() == nil && errors.Is(working.Err(), context.DeadlineExceeded) }
	exhaust := func(budget string) {
		inv.exhausted = budget
		switch budget {
		case "steps":
			inv.stopped = fmt.Sprintf("step budget of %d ran out", v.budget.Steps)
		case "tokens":
			inv.stopped = fmt.Sprintf("token budget of %d ran out", v.budget.Tokens)
		case "time":
			inv.stopped = fmt.Sprintf("time budget of %s ran out", v.budget.Time)
		}
	}
	used := 0 // tokens of the previous turn, the estimate for the next

	for !inv.submitted {
		switch {
		case inv.steps >= v.budget.Steps:
			exhaust("steps")
			return inv, nil
		case inv.tokens >= v.budget.Tokens:
			exhaust("tokens")
			return inv, nil
		}
		final, turn, tools := false, working, all
		if spec.final != "" {
			switch {
			case outOfTime():
				exhaust("time")
			case inv.steps == v.budget.Steps-1:
				exhaust("steps")
			case v.budget.Tokens-inv.tokens < used:
				exhaust("tokens")
			}
			if inv.exhausted != "" {
				final, turn, tools = true, ctx, []llm.ToolSpec{spec.submit}
				msgs = append(msgs, llm.Message{Role: llm.User, Content: spec.final})
			}
		}
		inv.steps++
		req := llm.Request{Model: v.model, Messages: redacted(msgs), Tools: tools}
		if err := v.audit.Append(v.now(), "llm.request", inc.ID, map[string]any{
			"step": inv.steps, "model": v.model, "promptVersion": spec.promptVersion, "messages": auditMessages(req.Messages), "tools": toolNames(tools),
		}); err != nil {
			return inv, err
		}
		resp, err := v.llm.Complete(turn, req)
		if err != nil {
			if aerr := v.audit.Append(v.now(), "llm.error", inc.ID, map[string]any{"step": inv.steps, "error": err.Error()}); aerr != nil {
				return inv, aerr
			}
			v.logger.Info(spec.milestone+".step", "incident", inc.ID, "step", inv.steps, "llm", v.model, "ok", false)
			switch {
			case final: // the budget that reserved this turn stays the reason
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				exhaust("time")
			case spec.final != "" && outOfTime():
				continue // the reserved turn is still to come
			default:
				inv.stopped = "the LLM request failed: " + err.Error()
			}
			return inv, nil
		}
		if err := v.audit.Append(v.now(), "llm.response", inc.ID, map[string]any{
			"step": inv.steps, "model": v.model, "answeredBy": resp.Model, "finishReason": resp.FinishReason, "usage": resp.Usage, "message": resp.Message,
		}); err != nil {
			return inv, err
		}
		v.logger.Info(spec.milestone+".step", "incident", inc.ID, "step", inv.steps, "llm", resp.Model, "ok", true)
		inv.models = append(inv.models, resp.Model)
		used = resp.Usage.InputTokens + resp.Usage.OutputTokens
		inv.tokens += used
		resp.Message.Role = llm.Assistant
		msgs = append(msgs, resp.Message)

		if len(resp.Message.ToolCalls) == 0 && !final {
			msgs = append(msgs, llm.Message{Role: llm.User, Content: spec.nudge})
			continue
		}
		// One submission per response, so the model reads what Gate 1 found
		// before it submits again.
		answered := false
		for _, tc := range resp.Message.ToolCalls {
			content := `{"error":"ignored: only one submission per response is read"}`
			if tc.Name != spec.submit.Name || !answered {
				content, err = v.toolResult(turn, inc, spec, tools, final, tc, &inv)
				if err != nil {
					return inv, err
				}
			}
			answered = answered || tc.Name == spec.submit.Name
			msgs = append(msgs, llm.Message{Role: llm.Tool, ToolCallID: tc.ID, Content: content})
		}
		if final {
			break
		}
	}
	if inv.exhausted == "" {
		inv.stopped = "the model submitted its " + spec.submission
	}
	return inv, nil
}

// toolResult runs one tool call and returns what the model reads back. It
// returns an error only when the audit log cannot be written.
func (v *Investigator) toolResult(ctx context.Context, inc triage.Incident, spec loopSpec, offered []llm.ToolSpec, last bool, tc llm.ToolCall, inv *loopRun) (string, error) {
	logStep := func(tool string, ok bool) {
		v.logger.Info(spec.milestone+".step", "incident", inc.ID, "step", inv.steps, "tool", tool, "ok", ok)
	}
	if tc.Name == spec.submit.Name {
		if err := spec.accept(tc.Arguments); err != nil {
			logStep(spec.submit.Name, false)
			// The decoder's message names the field that did not match.
			b, _ := json.Marshal(map[string]string{"error": "arguments do not match the " + spec.submit.Name + " schema: " + err.Error()})
			return string(b), nil
		}
		if spec.check != nil {
			feedback, err := spec.check(inv.ledger, last)
			if err != nil {
				return "", err
			}
			if feedback != "" {
				logStep(spec.submit.Name, false)
				return feedback, nil
			}
		}
		logStep(spec.submit.Name, true)
		inv.submitted = true
		return `{"ok":true}`, nil
	}
	if !slices.ContainsFunc(offered, func(t llm.ToolSpec) bool { return t.Name == tc.Name }) {
		logStep("(not offered)", false) // the name is the model's text, so it stays out
		return `{"error":"tool not offered"}`, nil
	}
	res, err := v.evidence.Query(ctx, inc.ID, evidence.Query{Tool: tc.Name, Target: *inc.Target})
	if errors.Is(err, errAudit) {
		return "", err
	}
	logStep(tc.Name, err == nil)
	inv.ledger = append(inv.ledger, ledgerEntry{Ref: res.Ref, Tool: tc.Name, OK: err == nil})
	if err != nil {
		// Redacted before framing, so a cut-off private key cannot take the
		// frame's end with it in the pass over the whole request.
		return frame(res.Ref, map[string]string{"error": redact.String(err.Error())}), nil
	}
	return frame(res.Ref, map[string]json.RawMessage{"data": res.Data}), nil
}

// frame is a tool result as the model reads it: the trusted Evidence ref,
// then what the tool read, labelled as untrusted data (ADR 0003 D4). The
// framed part is JSON from json.Marshal, which writes '<' as \u003c, so
// nothing inside can close the frame.
func frame(ref evidence.Ref, read any) string {
	r, _ := json.Marshal(map[string]evidence.Ref{"ref": ref}) // a Ref always marshals
	b, _ := json.Marshal(read)                                // so does redacted JSON
	return fmt.Sprintf("%s\n<untrusted-data>\n%s\n</untrusted-data>", r, b)
}

// redacted is msgs with the redactor run over every message's text and tool
// call arguments: the Control plane's pass before every LLM call (ADR 0003 D8).
func redacted(msgs []llm.Message) []llm.Message {
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Content = redact.String(out[i].Content)
		out[i].ToolCalls = slices.Clone(out[i].ToolCalls)
		for j := range out[i].ToolCalls {
			// Arguments are JSON text, so they get the JSON pass, which keeps
			// them valid: some providers refuse a request whose arguments are not.
			out[i].ToolCalls[j].Arguments = string(redact.JSON(json.RawMessage(out[i].ToolCalls[j].Arguments)))
		}
	}
	return out
}

// auditMessages is msgs with each tool result replaced by its digest, since
// evidence.query already holds what the tool read.
func auditMessages(msgs []llm.Message) []llm.Message {
	out := slices.Clone(msgs)
	for i, m := range out {
		if m.Role == llm.Tool {
			sum := sha256.Sum256([]byte(m.Content))
			out[i].Content = fmt.Sprintf("sha256:%s bytes:%d", hex.EncodeToString(sum[:]), len(m.Content))
		}
	}
	return out
}

func toolNames(tools []llm.ToolSpec) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}

// render is the RCA as a ticket comment. Every section has a fixed place
// and is always shown, so every RCA reads the same way; each Claim shows its
// citations, and a Claim that fails Gate 1 is labelled.
func (v *Investigator) render(inc triage.Incident, inv investigation, r *RCA, conf string) string {
	var b strings.Builder
	b.WriteString("## Root-cause analysis\n\n")
	failed := map[string][]string{}
	for _, f := range inv.failures {
		failed[f.of] = append(failed[f.of], oneLine(f.Reason))
	}
	tools := map[string]string{}
	for _, e := range inv.ledger {
		tools[e.Ref.CallID] = e.Tool
	}
	// The Control plane's own Claim is the gap withStop added; a model's
	// Claim of kind recorded is never shown as the Control plane's.
	ours := map[*Claim]bool{}
	if inv.cut() {
		ours[&r.Gaps[len(r.Gaps)-1]] = true
	}
	claims := func(cs []Claim) {
		if len(cs) == 0 {
			b.WriteString("_No claims._\n")
		}
		for i := range cs {
			c := cs[i]
			var cites []string
			for _, id := range c.Cites {
				id = oneLine(id)
				if t, ok := tools[id]; ok && c.Kind == Observed {
					cites = append(cites, fmt.Sprintf("`%s` (%s)", id, t))
				} else {
					cites = append(cites, id)
				}
			}
			cited := "cites nothing"
			switch {
			case ours[&cs[i]]:
				cited = "recorded by the Control plane"
			case len(cites) > 0:
				cited = "cites " + strings.Join(cites, ", ")
			}
			fmt.Fprintf(&b, "- **%s** (%s): %s · %s\n", oneLine(c.ID), oneLine(string(c.Kind)), oneLine(c.Statement), cited)
			if ours[&cs[i]] {
				continue
			}
			for _, reason := range failed[claimKey(c)] {
				fmt.Fprintf(&b, "  - ⚠ not based on source evidence: %s\n", reason)
			}
		}
	}
	heading := func(title string) { fmt.Fprintf(&b, "\n### %s\n\n", title) }

	switch stopped := oneLine(inv.stopped); {
	case inv.rca == nil:
		fmt.Fprintf(&b, "**Incomplete:** the investigation stopped before the model submitted an RCA: %s. The sections below hold what was gathered.\n\n", stopped)
	case !inv.submitted:
		fmt.Fprintf(&b, "**Incomplete:** the investigation stopped before the model repaired its RCA: %s. Its first RCA is shown.\n\n", stopped)
	case inv.cut():
		fmt.Fprintf(&b, "**Incomplete:** %s, so the model submitted its RCA on the last turn from what had been gathered.\n\n", stopped)
	}
	switch {
	case inv.rca == nil:
		b.WriteString("**Confidence:** low (no RCA from the model)\n")
	case len(inv.failures) > 0:
		fmt.Fprintf(&b, "**Confidence:** low (capped from %q: the RCA fails Gate 1 after %d %s)\n", inv.rca.Confidence.Level, inv.attempts, plural(inv.attempts, "attempt"))
	default:
		fmt.Fprintf(&b, "**Confidence:** %s\n", conf)
	}
	for _, reason := range failed[""] {
		fmt.Fprintf(&b, "\n- ⚠ fails Gate 1: %s", reason)
	}
	if len(failed[""]) > 0 {
		b.WriteString("\n")
	}

	heading("Summary")
	claims(r.Summary)
	heading("Started at")
	if r.StartedAt.At == "" {
		b.WriteString("_Not known._\n\n")
	} else {
		fmt.Fprintf(&b, "At %s\n\n", oneLine(r.StartedAt.At))
	}
	claims(r.StartedAt.Claims)
	heading("Introduced by")
	switch ib := r.IntroducedBy; ib.Type {
	case "":
		b.WriteString("_Not determined._\n\n")
	case NoneFound:
		b.WriteString("**None found** (`none_found`): no change was found that introduced this.\n\n")
	default:
		fmt.Fprintf(&b, "Change: %s `%s`", oneLine(string(ib.Type)), oneLine(ib.Ref))
		// A target with no namespace is in the Incident's.
		if t := ib.Target; t != nil && inc.Target != nil && (t.Namespace != "" && t.Namespace != inc.Target.Namespace || !strings.EqualFold(t.Kind, inc.Target.Kind) || t.Name != inc.Target.Name) {
			fmt.Fprintf(&b, " on `%s`, another Target than this Incident's (`%s`)", oneLine(t.String()), inc.Target)
		}
		b.WriteString("\n\n")
	}
	claims(r.IntroducedBy.Claims)
	heading("Impact")
	claims(r.Impact)
	heading("Confidence")
	claims(r.Confidence.Claims)
	heading("Evidence ledger")
	for _, part := range []struct {
		title string
		cs    []Claim
	}{
		{"Affected", r.EvidenceLedger.Affected},
		{"Checked and healthy", r.EvidenceLedger.CheckedHealthy},
		{"Changed for another reason", r.EvidenceLedger.ChangedOtherReason},
		{"Not checked", r.EvidenceLedger.NotChecked},
	} {
		fmt.Fprintf(&b, "**%s**\n\n", part.title)
		claims(part.cs)
		b.WriteString("\n")
	}
	heading("Gaps")
	claims(r.Gaps)

	heading("Evidence queries")
	if len(inv.ledger) == 0 {
		b.WriteString("_No Evidence queries._\n")
	}
	for _, e := range inv.ledger {
		outcome := "ok"
		if !e.OK {
			outcome = "unavailable"
		}
		fmt.Fprintf(&b, "- `%s`: %s on `%s`, %s to %s, %s\n", e.Ref.CallID, e.Tool, e.Ref.Target,
			e.Ref.Window.Start.UTC().Format(time.RFC3339), e.Ref.Window.End.UTC().Format(time.RFC3339), outcome)
	}
	answered := slices.Compact(slices.Clone(inv.models))
	fmt.Fprintf(&b, "\nModel `%s` (answered by %s) · prompt %s · %d steps, %d tokens · %d RCA %s · %s\n",
		v.model, codeList(answered), PromptVersion, inv.steps, inv.tokens, inv.attempts, plural(inv.attempts, "attempt"), inv.stopped)
	return b.String()
}

// confidence is the RCA's level after Gate 1: low without an RCA from the
// model or when any check fails, whatever level the model gave.
func confidence(inv investigation) string {
	if inv.rca == nil || len(inv.failures) > 0 {
		return "low"
	}
	return inv.rca.Confidence.Level
}

// oneLine is s with its line breaks collapsed, so text the model wrote cannot
// break the ticket's layout.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func codeList(ss []string) string {
	if len(ss) == 0 {
		return "none"
	}
	return "`" + strings.Join(ss, "`, `") + "`"
}
