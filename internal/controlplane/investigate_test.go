package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/store"
)

// fakeLink stands in for every Sensor: it answers each Call with canned data,
// or with a tool error for the tools in fail.
type fakeLink struct {
	mu    sync.Mutex
	calls []evidence.Call
	fail  map[string]bool
}

func (f *fakeLink) Call(_ context.Context, _ string, c evidence.Call) (evidence.Answer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	if f.fail[c.Tool] {
		return evidence.Answer{Error: "sensor-side failure"}, nil
	}
	return evidence.Answer{Data: json.RawMessage(fmt.Sprintf(`{"tool":%q,"replicaSet":"orders-new","state":"CrashLoopBackOff"}`, c.Tool))}, nil
}

func (f *fakeLink) Online(string) bool { return true }

func (f *fakeLink) callIDs() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, c := range f.calls {
		out[c.ID] = c.Tool
	}
	return out
}

// scriptedLLM answers request n with script(n, request); it never touches the
// network.
type scriptedLLM struct {
	mu     sync.Mutex
	n      int
	script func(n int, req llm.Request) llm.Response
}

func (s *scriptedLLM) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	resp := s.script(s.n, req)
	if resp.Model == "" {
		resp.Model = fmt.Sprintf("vendor/free-model-%d", s.n)
	}
	resp.Usage = llm.Usage{InputTokens: 100, OutputTokens: 20}
	return resp, nil
}

func callTools(names ...string) llm.Response {
	m := llm.Message{Role: llm.Assistant}
	for i, n := range names {
		m.ToolCalls = append(m.ToolCalls, llm.ToolCall{ID: fmt.Sprintf("tc%d", i), Name: n, Arguments: "{}"})
	}
	return llm.Response{Message: m, FinishReason: "tool_calls"}
}

// submit submits rca, with introduced_by none_found when it names no type and
// its last summary claim repeated in every other field that needs one and has
// none, so a test RCA passes Gate 1 on its claims alone.
func submit(rca RCA) llm.Response {
	if n := len(rca.Summary); n > 0 {
		fill := rca.Summary[n-1]
		fill.ID = "fill"
		for _, field := range []*[]Claim{&rca.IntroducedBy.Claims, &rca.Impact, &rca.Confidence.Claims, &rca.EvidenceLedger.Affected} {
			if len(*field) == 0 {
				*field = []Claim{fill}
			}
		}
	}
	if rca.IntroducedBy.Type == "" {
		rca.IntroducedBy.Type = NoneFound
	}
	b, _ := json.Marshal(rca)
	return llm.Response{Message: llm.Message{Role: llm.Assistant, ToolCalls: []llm.ToolCall{{ID: "final", Name: "submit_rca", Arguments: string(b)}}}, FinishReason: "tool_calls"}
}

// refsIn returns the call ids of the Evidence refs in req's tool results, by
// the tool that produced them. A framed result's ref is its first line.
func refsIn(t *testing.T, req llm.Request) map[string]string {
	t.Helper()
	calls := map[string]string{}
	for _, m := range req.Messages {
		if m.Role == llm.Assistant {
			for _, tc := range m.ToolCalls {
				calls[tc.ID] = tc.Name
			}
		}
	}
	out := map[string]string{}
	for _, m := range req.Messages {
		if m.Role != llm.Tool {
			continue
		}
		var res struct {
			Ref evidence.Ref `json:"ref"`
		}
		first, _, _ := strings.Cut(m.Content, "\n")
		if err := json.Unmarshal([]byte(first), &res); err != nil {
			t.Fatalf("tool result is not JSON: %v: %s", err, m.Content)
		}
		if res.Ref.CallID != "" {
			out[calls[m.ToolCallID]] = res.Ref.CallID
		}
	}
	return out
}

func startRCA(t *testing.T, model llm.Client, l *fakeLink, budget Budget) *harness {
	t.Helper()
	return startWith(t, t.TempDir(), &fakeTickets{}, prodAndStaging(), nil, func(_ *store.Store, log *audit.Log, tickets Ticketing, logger *slog.Logger, now func() time.Time) *Investigator {
		ev := NewEvidence([]Location{{Name: "prod", Environment: "production", Token: "x"}}, l, log, now)
		return NewInvestigator(model, "openrouter/free", budget, ev, Remediation{}, tickets, log, logger, now)
	})
}

var testBudget = Budget{Steps: 4, Tokens: 100_000, Time: time.Minute}

// rcaComment waits for the investigations to finish and returns the one RCA
// comment on ticket ref.
func (h *harness) rcaComment(ref string) string {
	h.t.Helper()
	h.cp.Wait()
	var out []string
	for _, c := range h.tickets.comments {
		if c.ref == ref && strings.Contains(c.body, "Root-cause analysis") {
			out = append(out, c.body)
		}
	}
	if len(out) != 1 {
		h.t.Fatalf("RCA comments on %s = %d, want 1: %+v", ref, len(out), h.tickets.comments)
	}
	return out[0]
}

func TestAlertGetsAnRCAWhoseClaimsCiteTheEvidenceQueries(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state", "events")
		}
		refs := refsIn(t, req)
		return submit(RCA{
			Summary: []Claim{
				{ID: "c1", Statement: "The new ReplicaSet orders-new is crash-looping.", Kind: Observed, Cites: []string{refs["workload_state"]}},
				{ID: "c2", Statement: "Events show back-off restarting the container.", Kind: Observed, Cites: []string{refs["events"]}},
			},
			Confidence: Confidence{Level: "medium", Claims: []Claim{
				{ID: "c3", Statement: "The rollout introduced the crash.", Kind: Inferred, Cites: []string{"c1", "c2"}},
			}},
		})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	ids := l.callIDs()
	if len(ids) != 2 {
		t.Fatalf("Evidence queries = %v, want workload_state and events", ids)
	}
	for id, tool := range ids {
		if !strings.Contains(body, id) {
			t.Errorf("RCA does not cite %s call %s:\n%s", tool, id, body)
		}
	}
	for _, want := range []string{"orders-new is crash-looping", "**c3**", "c1, c2", "medium"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "not based on source evidence") || strings.Contains(body, "fails Gate 1") {
		t.Errorf("a well-cited RCA failed Gate 1:\n%s", body)
	}
	for _, c := range l.calls {
		if c.Target.Name != "orders" || c.Target.Location != "prod" {
			t.Errorf("query read %s, want the Incident's Target", c.Target)
		}
	}
}

func TestGate1CatchesARefFromAnotherIncidentAndAFailedCall(t *testing.T) {
	l := &fakeLink{fail: map[string]bool{"events": true}}
	var first string // the orders Incident's workload_state ref
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n%2 == 1 {
			return callTools("workload_state", "events")
		}
		refs := refsIn(t, req)
		if first == "" {
			first = refs["workload_state"]
			return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "orders is crash-looping.", Kind: Observed, Cites: []string{first}}},
				Confidence: Confidence{Level: "high", Claims: []Claim{{ID: "c2", Statement: "Seen directly.", Kind: Inferred, Cites: []string{"c1"}}}}})
		}
		return submit(RCA{
			Summary: []Claim{
				{ID: "c1", Statement: "Borrowed from orders.", Kind: Observed, Cites: []string{first}},
				{ID: "c2", Statement: "From the failed events call.", Kind: Observed, Cites: []string{refs["events"]}},
				{ID: "c3", Statement: "Fine on its own.", Kind: Observed, Cites: []string{refs["workload_state"]}},
			},
			Confidence: Confidence{Level: "high", Claims: []Claim{{ID: "c4", Statement: "Follows from nothing.", Kind: Inferred, Cites: []string{"c9"}}}},
		})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()
	h.send(tokenProd, alert("KubePodCrashLooping", "bbb", map[string]string{"namespace": "demo", "deployment": "inventory"}))

	if body := h.rcaComment("1"); strings.Contains(body, "not based on source evidence") || !strings.Contains(body, "**Confidence:** high") {
		t.Errorf("first RCA should pass:\n%s", body)
	}
	// The second RCA fails, goes back to the model, and fails the same way.
	body := h.rcaComment("2")
	for _, want := range []string{
		"**Confidence:** low (capped from \"high\": the RCA fails Gate 1 after 2 attempts)",
		"cites " + first + ", which is not an Evidence query of this Incident",
		"whose Evidence query failed",
		"cites c9, which is not another claim",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if n := strings.Count(body, "⚠ not based on source evidence"); n != 3 {
		t.Errorf("%d Gate 1 failures, want 3 (c1, c2, c4):\n%s", n, body)
	}
	gates := ofType(h.auditLog(), "gate1.rca")
	if len(gates) != 3 || !strings.Contains(string(gates[2].Data), `"passed":false`) || !strings.Contains(string(gates[2].Data), `"attempt":2`) || gates[2].Incident != 2 {
		t.Errorf("gate1.rca audit = %+v", gates)
	}
	if final := ofType(h.auditLog(), "rca.final"); len(final) != 2 || !strings.Contains(string(final[1].Data), `"confidence":"low"`) {
		t.Errorf("rca.final audit = %+v", final)
	}
}

func TestAModelThatNeverStopsIsCutOffByTheStepBudget(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(int, llm.Request) llm.Response { return callTools("workload_state") }}
	h := startRCA(t, model, l, Budget{Steps: 3, Tokens: 100_000, Time: time.Minute})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if model.n != 3 || len(l.callIDs()) != 2 {
		t.Errorf("LLM requests %d, Evidence queries %d; want 3 and 2", model.n, len(l.callIDs()))
	}
	for _, want := range []string{"**Incomplete:** the investigation stopped before the model submitted an RCA", "step budget of 3 ran out", "**Confidence:** low"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	for id := range l.callIDs() {
		if !strings.Contains(body, id) {
			t.Errorf("Evidence list lacks %s:\n%s", id, body)
		}
	}
}

// Seen live: a free model repeated summary claims under confidence. The same
// claim twice is one claim; one id for two different claims is not.
func TestGate1TakesARepeatedClaimOnceAndRefusesAReusedID(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n%2 == 1 {
			return callTools("workload_state")
		}
		ref := refsIn(t, req)["workload_state"]
		c1 := Claim{ID: "c1", Statement: "Crash-looping.", Kind: Observed, Cites: []string{ref}}
		other := c1
		if n >= 4 { // the second Incident, both attempts
			other.Statement = "Something else."
		}
		return submit(RCA{Summary: []Claim{c1}, Confidence: Confidence{Level: "high", Claims: []Claim{other}}})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()
	h.send(tokenProd, alert("KubePodCrashLooping", "bbb", map[string]string{"namespace": "demo", "deployment": "inventory"}))

	if body := h.rcaComment("1"); strings.Contains(body, "not based on source evidence") {
		t.Errorf("a repeated claim failed Gate 1:\n%s", body)
	}
	body := h.rcaComment("2")
	if n := strings.Count(body, `not based on source evidence: claim id "c1" names two different claims`); n != 2 { // shown under both
		t.Errorf("reused id reported %d times, want once per claim shown (2):\n%s", n, body)
	}
}

// Seen live: a free model gave confidence.claims as claim ids. Told what did
// not match, it can submit again.
func TestAMalformedSubmissionIsExplainedToTheModel(t *testing.T) {
	l := &fakeLink{}
	var told string
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		switch n {
		case 1:
			return callTools("workload_state")
		case 2:
			return llm.Response{Message: llm.Message{Role: llm.Assistant, ToolCalls: []llm.ToolCall{{ID: "bad", Name: "submit_rca",
				Arguments: `{"summary":[],"confidence":{"level":"high","claims":["c1"]}}`}}}}
		}
		told = req.Messages[len(req.Messages)-1].Content
		refs := refsIn(t, req)
		return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "Crash-looping.", Kind: Observed, Cites: []string{refs["workload_state"]}}},
			Confidence: Confidence{Level: "high", Claims: []Claim{{ID: "c2", Statement: "Seen directly.", Kind: Inferred, Cites: []string{"c1"}}}}})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if !strings.Contains(told, "confidence.claims") {
		t.Errorf("the model was told %q, want the field that did not match", told)
	}
	if !strings.Contains(body, "**Confidence:** high") || !strings.Contains(body, "Crash-looping.") {
		t.Errorf("the resubmitted RCA was not written:\n%s", body)
	}
}

func TestAnInvestigationIsAuditedWholeAndReproducibly(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		switch n {
		case 1:
			return callTools("workload_state", "events")
		case 2:
			return llm.Response{Message: llm.Message{Role: llm.Assistant, Content: "I think it is the rollout."}, FinishReason: "stop"}
		}
		refs := refsIn(t, req)
		return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "Crash-looping.", Kind: Observed, Cites: []string{refs["workload_state"]}}},
			Confidence: Confidence{Level: "medium", Claims: []Claim{{ID: "c2", Statement: "Directly observed.", Kind: Inferred, Cites: []string{"c1"}}}}})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()

	log := h.auditLog()
	for _, e := range log {
		if strings.Contains(string(e.Data), "CrashLoopBackOff") {
			t.Errorf("%s holds raw tool output: %s", e.Type, e.Data)
		}
	}
	reqs, resps := ofType(log, "llm.request"), ofType(log, "llm.response")
	if len(reqs) != 3 || len(resps) != 3 {
		t.Fatalf("llm.request %d, llm.response %d; want 3 each", len(reqs), len(resps))
	}
	for i, e := range resps {
		var got struct {
			Model, AnsweredBy string
			Message           llm.Message
		}
		if err := json.Unmarshal(e.Data, &got); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("vendor/free-model-%d", i+1); got.Model != "openrouter/free" || got.AnsweredBy != want || e.Incident != 1 {
			t.Errorf("response %d: model %q answeredBy %q incident %d; want openrouter/free, %s, 1", i, got.Model, got.AnsweredBy, e.Incident, want)
		}
	}
	if !strings.Contains(string(resps[1].Data), "I think it is the rollout.") {
		t.Errorf("response text not audited: %s", resps[1].Data)
	}
	if req := string(reqs[2].Data); !strings.Contains(req, `"promptVersion":"`+PromptVersion+`"`) || !strings.Contains(req, "Call submit_rca") || !strings.Contains(req, "sha256:") {
		t.Errorf("request not audited whole: %s", req)
	}
	if q := ofType(log, "evidence.query"); len(q) != 2 || q[0].Incident != 1 {
		t.Errorf("evidence.query = %+v, want 2 under Incident 1", q)
	}
	for _, typ := range []string{"investigation.started", "investigation.finished"} {
		e := ofType(log, typ)
		if len(e) != 1 || !strings.Contains(string(e[0].Data), `"model":"openrouter/free"`) || !strings.Contains(string(e[0].Data), `"promptVersion":"`+PromptVersion+`"`) {
			t.Errorf("%s = %+v", typ, e)
		}
	}
	if f := ofType(log, "investigation.finished"); !strings.Contains(string(f[0].Data), `"answeredBy":["vendor/free-model-1","vendor/free-model-2","vendor/free-model-3"]`) {
		t.Errorf("investigation.finished lacks the answering models: %s", f[0].Data)
	}
	if c := ofType(log, "ticket.commented"); len(c) != 2 || !strings.Contains(string(c[0].Data), `"kind":"rca"`) {
		t.Errorf("ticket.commented = %+v", c)
	}
}

// auditData returns the Data of each audit entry of typ, decoded.
func (h *harness) auditData(typ string) []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, e := range ofType(h.auditLog(), typ) {
		var m map[string]any
		if err := json.Unmarshal(e.Data, &m); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestAnRCAThatFailsGate1IsRepairedOnceAndBothAttemptsAreAudited(t *testing.T) {
	l := &fakeLink{}
	var feedback string
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		refs := refsIn(t, req)
		cited := Claim{ID: "c1", Statement: "orders-new crash-loops.", Kind: Observed, Cites: []string{refs["workload_state"]}}
		switch n {
		case 1:
			return callTools("workload_state", "events")
		case 2:
			return submit(RCA{Summary: []Claim{cited, {ID: "c2", Statement: "Uncited guess about the rollout.", Kind: Observed}},
				Confidence: Confidence{Level: "medium", Claims: []Claim{{ID: "c3", Statement: "Seen directly.", Kind: Inferred, Cites: []string{"c1"}}}}})
		}
		feedback = req.Messages[len(req.Messages)-1].Content
		return submit(RCA{Summary: []Claim{cited, {ID: "c2", Statement: "Events show back-off since the rollout.", Kind: Observed, Cites: []string{refs["events"]}}},
			Confidence: Confidence{Level: "medium", Claims: []Claim{{ID: "c3", Statement: "Seen directly.", Kind: Inferred, Cites: []string{"c1", "c2"}}}}})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	for _, want := range []string{"Events show back-off since the rollout.", "**Confidence:** medium", "2 RCA attempts"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Uncited guess") || strings.Contains(body, "not based on source evidence") {
		t.Errorf("the ticket shows the first attempt:\n%s", body)
	}
	if !strings.Contains(feedback, `{"claim":"c2","reason":"cites nothing"}`) || !strings.Contains(feedback, "only chance to repair") {
		t.Errorf("the model was told %q, want the Gate 1 findings", feedback)
	}
	gates := h.auditData("gate1.rca")
	if len(gates) != 2 {
		t.Fatalf("gate1.rca = %+v, want one per attempt", gates)
	}
	for i, want := range []map[string]any{
		{"attempt": float64(1), "passed": false, "repair": true},
		{"attempt": float64(2), "passed": true, "repair": false},
	} {
		for k, v := range want {
			if gates[i][k] != v {
				t.Errorf("gate1.rca %d: %s = %v, want %v", i+1, k, gates[i][k], v)
			}
		}
	}
	if s := fmt.Sprint(gates[0]["rca"]); !strings.Contains(s, "Uncited guess") {
		t.Errorf("the first attempt is not audited: %s", s)
	}
	if f := h.auditData("rca.final"); len(f) != 1 || f[0]["attempts"] != float64(2) || f[0]["confidence"] != "medium" || f[0]["from"] != "model" {
		t.Errorf("rca.final = %+v", f)
	}
}

func TestAnRCAThatFailsTwiceIsLabelledAndCappedAtLow(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state")
		}
		refs := refsIn(t, req)
		return submit(RCA{
			Summary: []Claim{
				{ID: "c2", Statement: "The database is down.", Kind: Observed},
				{ID: "c1", Statement: "orders-new crash-loops.", Kind: Observed, Cites: []string{refs["workload_state"]}},
			},
			Confidence: Confidence{Level: "high", Claims: []Claim{{ID: "c3", Statement: "Certain.", Kind: Inferred, Cites: []string{"c1", "c2"}}}},
		})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	for _, want := range []string{
		"- **c2** (observed): The database is down. · cites nothing\n  - ⚠ not based on source evidence: cites nothing",
		"**Confidence:** low (capped from \"high\": the RCA fails Gate 1 after 2 attempts)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if n := strings.Count(body, "not based on source evidence"); n != 1 {
		t.Errorf("%d claims labelled, want only c2:\n%s", n, body)
	}
	if g := h.auditData("gate1.rca"); len(g) != 2 || g[1]["passed"] != false || g[1]["repair"] != false {
		t.Errorf("gate1.rca = %+v, want two failed attempts, the second not sent back", g)
	}
	if f := h.auditData("rca.final"); len(f) != 1 || f[0]["confidence"] != "low" || f[0]["passed"] != false {
		t.Errorf("rca.final = %+v", f)
	}
	if model.n != 3 {
		t.Errorf("LLM requests %d, want 3: one repair only", model.n)
	}
}

func TestTheTokenBudgetRunningOutStillWritesAnRCAWithTheGap(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(int, llm.Request) llm.Response { return callTools("workload_state") }}
	// Each response uses 120 tokens: the third crosses 250.
	h := startRCA(t, model, l, Budget{Steps: 10, Tokens: 250, Time: time.Minute})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if model.n != 3 {
		t.Errorf("LLM requests %d, want 3", model.n)
	}
	_, gaps, _ := strings.Cut(body, "### Gaps")
	gaps, _, _ = strings.Cut(gaps, "### Evidence queries")
	if !strings.Contains(gaps, "**stopped** (recorded): The investigation stopped before the model submitted an RCA: token budget of 250 ran out. · recorded by the Control plane") {
		t.Errorf("gaps do not name the exhaustion:\n%s", body)
	}
	for _, want := range []string{"**Incomplete:**", "**Confidence:** low (no RCA from the model)", "### Summary", "### Evidence ledger"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	for id := range l.callIDs() {
		if !strings.Contains(body, id) {
			t.Errorf("Evidence queries lack %s:\n%s", id, body)
		}
	}
	f := h.auditData("rca.final")
	if len(f) != 1 || f[0]["from"] != "control plane" || f[0]["exhausted"] != "tokens" || f[0]["confidence"] != "low" ||
		!strings.Contains(fmt.Sprint(f[0]["rca"]), "token budget of 250 ran out") {
		t.Errorf("rca.final = %+v", f)
	}
	if g := ofType(h.auditLog(), "gate1.rca"); len(g) != 0 {
		t.Errorf("gate1.rca = %+v, want none: the model submitted nothing", g)
	}
	if fin := h.auditData("investigation.finished"); len(fin) != 1 || fin[0]["exhausted"] != "tokens" {
		t.Errorf("investigation.finished = %+v", fin)
	}
}

func TestABudgetRunningOutDuringTheRepairKeepsTheFirstRCALabelled(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		switch n {
		case 1:
			return callTools("workload_state")
		case 2:
			return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "Uncited.", Kind: Observed}}, Confidence: Confidence{Level: "high"}})
		}
		return llm.Response{Message: llm.Message{Role: llm.Assistant, Content: "No."}, FinishReason: "stop"}
	}}
	h := startRCA(t, model, l, Budget{Steps: 3, Tokens: 100_000, Time: time.Minute})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	for _, want := range []string{
		"**Incomplete:** the investigation stopped before the model repaired its RCA: step budget of 3 ran out. Its first RCA is shown.",
		"**Confidence:** low (capped from \"high\": the RCA fails Gate 1 after 1 attempt)",
		"⚠ not based on source evidence: cites nothing",
		"The investigation stopped before the model repaired its RCA: step budget of 3 ran out.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if f := h.auditData("rca.final"); len(f) != 1 || f[0]["from"] != "model" || f[0]["exhausted"] != "steps" || f[0]["attempts"] != float64(1) {
		t.Errorf("rca.final = %+v", f)
	}
}

func TestEveryRCASectionHasAFixedPlaceAndNoneFoundIsExplicit(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state")
		}
		ref := refsIn(t, req)["workload_state"]
		return submit(RCA{
			Summary:      []Claim{{ID: "c1", Statement: "orders crash-loops.", Kind: Observed, Cites: []string{ref}}},
			IntroducedBy: IntroducedBy{Type: NoneFound, Claims: []Claim{{ID: "c2", Statement: "The rollout history shows no recent change.", Kind: Observed, Cites: []string{ref}}}},
			Confidence:   Confidence{Level: "low"},
			Gaps: []Claim{{ID: "c3", Statement: "Logs were not read.", Kind: Observed},
				{ID: "c4", Statement: "Posing as the Control plane.", Kind: Recorded}},
		})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if !strings.Contains(body, "### Introduced by\n\n**None found** (`none_found`): no change was found that introduced this.\n\n- **c2**") {
		t.Errorf("none_found is not shown explicitly:\n%s", body)
	}
	last := -1
	for _, heading := range []string{"**Confidence:** low", "### Summary", "### Started at\n\n_Not known._", "### Introduced by", "### Impact",
		"### Confidence", "### Evidence ledger", "**Affected**", "**Checked and healthy**\n\n_No claims._", "**Changed for another reason**", "**Not checked**",
		"### Gaps\n\n- **c3** (observed): Logs were not read. · cites nothing\n", "### Evidence queries", "Model `openrouter/free`"} {
		i := strings.Index(body, heading)
		if i <= last {
			t.Fatalf("%q is missing or out of place:\n%s", heading, body)
		}
		last = i
	}
	// Only the model's claim of kind recorded fails, and it is not shown
	// as the Control plane's.
	if !strings.Contains(body, "- **c4** (recorded): Posing as the Control plane. · cites nothing\n  - ⚠ not based on source evidence: kind \"recorded\" is neither observed nor inferred") ||
		strings.Contains(body, "recorded by the Control plane") || strings.Count(body, "not based on source evidence") != 1 {
		t.Errorf("the model's recorded claim is not labelled as its own, or an uncited gap was labelled:\n%s", body)
	}
}

func TestAChangeOnAnotherTargetLeavesTheIncidentsTargetAlone(t *testing.T) {
	l := &fakeLink{}
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n%2 == 1 {
			return callTools("workload_state")
		}
		ref := refsIn(t, req)["workload_state"]
		return submit(RCA{
			Summary: []Claim{{ID: "c1", Statement: "orders fails calling inventory, rolled out just before.", Kind: Observed, Cites: []string{ref}}},
			IntroducedBy: IntroducedBy{Type: RolloutRevision, Ref: "inventory-5f7c9", Target: &ChangeTarget{Namespace: "demo", Kind: "Deployment", Name: "inventory"},
				Claims: []Claim{{ID: "c2", Statement: "inventory's new revision dropped the /stock endpoint.", Kind: Inferred, Cites: []string{"c1"}}}},
			Confidence: Confidence{Level: "medium"},
		})
	}}
	h := startRCA(t, model, l, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if !strings.Contains(body, "rollout_revision `inventory-5f7c9` on `demo/Deployment/inventory`, another Target than this Incident's (`prod/demo/Deployment/orders`)") {
		t.Errorf("the change on inventory is not shown:\n%s", body)
	}
	if strings.Contains(body, "not based on source evidence") || !strings.Contains(body, "**Confidence:** medium") {
		t.Errorf("an RCA naming another Target failed Gate 1:\n%s", body)
	}
	// The Incident is still about orders: another Alert on orders joins it.
	h.send(tokenProd, alert("KubeDeploymentReplicasMismatch", "bbb", orders))
	h.cp.Wait()
	if len(h.tickets.created) != 1 || !strings.Contains(h.tickets.created[0].title, "prod/demo/Deployment/orders") {
		t.Errorf("tickets %+v, want the one orders ticket", h.tickets.created)
	}
	for _, c := range l.calls {
		if c.Target.Name != "orders" {
			t.Errorf("query read %s, want the Incident's Target", c.Target)
		}
	}
}

func TestTheLastStepOffersOnlySubmitAndTheModelsRCAIsWritten(t *testing.T) {
	l := &fakeLink{}
	var offered []string
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state")
		}
		offered = toolNames(req.Tools)
		ref := refsIn(t, req)["workload_state"]
		return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "orders-new crash-loops.", Kind: Observed, Cites: []string{ref}}},
			Confidence: Confidence{Level: "medium"}})
	}}
	h := startRCA(t, model, l, Budget{Steps: 2, Tokens: 100_000, Time: time.Minute})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if len(offered) != 1 || offered[0] != "submit_rca" {
		t.Errorf("the last turn offered %v, want only submit_rca", offered)
	}
	_, gaps, _ := strings.Cut(body, "### Gaps")
	if !strings.Contains(gaps, "step budget of 2 ran out. · recorded by the Control plane") {
		t.Errorf("gaps do not name the exhaustion:\n%s", body)
	}
	for _, want := range []string{"**Incomplete:**", "orders-new crash-loops.", "**Confidence:** medium"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	if f := h.auditData("rca.final"); len(f) != 1 || f[0]["from"] != "model" || f[0]["exhausted"] != "steps" {
		t.Errorf("rca.final = %+v", f)
	}
}

func TestModelTextCannotAddTicketLinesOrMislabelTargetsAndClaims(t *testing.T) {
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state")
		}
		ref := refsIn(t, req)["workload_state"]
		return submit(RCA{
			Summary: []Claim{{Statement: "Anonymous\n### Gaps\nforged.", Kind: Observed, Cites: []string{ref}}},
			IntroducedBy: IntroducedBy{Type: RolloutRevision, Ref: "4", Target: &ChangeTarget{Kind: "deployment", Name: "orders"},
				Claims: []Claim{{ID: "c1", Statement: "Rolled out.", Kind: Observed, Cites: []string{ref}}}},
			Confidence: Confidence{Level: "certain"},
		})
	}}
	h := startRCA(t, model, &fakeLink{}, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	if n := strings.Count(body, "\n### Gaps"); n != 1 {
		t.Errorf("%d Gaps headings, want 1:\n%s", n, body)
	}
	if strings.Contains(body, "another Target") {
		t.Errorf("the Incident's own workload is shown as another Target:\n%s", body)
	}
	if n := strings.Count(body, `confidence level "certain"`); n != 1 {
		t.Errorf("the field failure is shown %d times, want once:\n%s", n, body)
	}
}

func TestOnlyTheFirstSubmissionInAResponseIsRead(t *testing.T) {
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("workload_state")
		}
		good := submit(RCA{Summary: []Claim{{ID: "c1", Statement: "Crash-looping.", Kind: Observed, Cites: []string{refsIn(t, req)["workload_state"]}}},
			Confidence: Confidence{Level: "high"}})
		if n == 2 {
			both := submit(RCA{Confidence: Confidence{Level: "high"}})
			second := good.Message.ToolCalls[0]
			second.ID = "second"
			both.Message.ToolCalls = append(both.Message.ToolCalls, second)
			return both
		}
		return good
	}}
	h := startRCA(t, model, &fakeLink{}, testBudget)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	h.rcaComment("1")
	if g := h.auditData("gate1.rca"); model.n != 3 || len(g) != 2 || g[0]["repair"] != true || g[1]["passed"] != true {
		t.Errorf("LLM requests %d, gate1.rca = %+v; want the repair to take its own turn", model.n, g)
	}
}

// stallingLLM asks for workload_state, stalls until its second request is
// cancelled, then submits.
type stallingLLM struct {
	t *testing.T
	n int
}

func (s *stallingLLM) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	s.n++
	switch s.n {
	case 1:
		return callTools("workload_state"), nil
	case 2:
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	ref := refsIn(s.t, req)["workload_state"]
	return submit(RCA{Summary: []Claim{{ID: "c1", Statement: "orders-new crash-loops.", Kind: Observed, Cites: []string{ref}}},
		Confidence: Confidence{Level: "medium"}}), nil
}

func TestTheEndOfTheTimeBudgetIsKeptForSubmitting(t *testing.T) {
	h := startRCA(t, &stallingLLM{t: t}, &fakeLink{}, Budget{Steps: 10, Tokens: 100_000, Time: time.Second})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	_, gaps, _ := strings.Cut(body, "### Gaps")
	if !strings.Contains(body, "orders-new crash-loops.") || !strings.Contains(gaps, "time budget of 1s ran out") {
		t.Errorf("the model's RCA with the exhaustion in gaps was not written:\n%s", body)
	}
}

// slowLLM asks for workload_state, then answers only when its request is
// cancelled.
type slowLLM struct{ n int }

func (s *slowLLM) Complete(ctx context.Context, _ llm.Request) (llm.Response, error) {
	s.n++
	if s.n == 1 {
		return callTools("workload_state"), nil
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func TestTheTimeBudgetRunningOutStillWritesAnRCAWithTheGap(t *testing.T) {
	h := startRCA(t, &slowLLM{}, &fakeLink{}, Budget{Steps: 10, Tokens: 100_000, Time: 200 * time.Millisecond})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	body := h.rcaComment("1")
	_, gaps, _ := strings.Cut(body, "### Gaps")
	if !strings.Contains(gaps, "time budget of 200ms ran out") || !strings.Contains(body, "**Incomplete:**") {
		t.Errorf("gaps do not name the exhaustion:\n%s", body)
	}
	if f := h.auditData("rca.final"); len(f) != 1 || f[0]["exhausted"] != "time" || f[0]["confidence"] != "low" {
		t.Errorf("rca.final = %+v", f)
	}
}
