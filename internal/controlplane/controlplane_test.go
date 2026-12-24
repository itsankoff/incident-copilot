package controlplane

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/alertmanager"
	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/signal"
	"github.com/itsankoff/incident-copilot/internal/store"
	"github.com/itsankoff/incident-copilot/internal/triage"
)

var t0 = time.Date(2026, 10, 21, 3, 0, 0, 0, time.UTC)

const (
	tokenProd    = "prod-token"
	tokenStaging = "staging-token"
	secretNote   = "SECRET-ANNOTATION-TEXT"
)

type ticket struct{ ref, title, body string }
type comment struct{ ref, body string }

// fakeTickets records what the Control plane writes to the ticketing system,
// and holds each ticket's state.
type fakeTickets struct {
	mu       sync.Mutex
	created  []ticket
	comments []comment
	closes   []string          // refs the Control plane closed
	retitled []ticket          // title changes, without a body
	closed   map[string]string // ref to close reason, by anyone
	fail     bool
	onState  func() // called before each State answers
}

// closeByHuman closes ticket ref with reason, as a human would.
func (f *fakeTickets) closeByHuman(ref, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed == nil {
		f.closed = map[string]string{}
	}
	f.closed[ref] = reason
}

func (f *fakeTickets) State(_ context.Context, ref string) (bool, string, error) {
	f.mu.Lock()
	hook := f.onState
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return false, "", errors.New("ticketing down")
	}
	reason, ok := f.closed[ref]
	return ok, reason, nil
}

func (f *fakeTickets) Close(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("ticketing down")
	}
	f.closes = append(f.closes, ref)
	if f.closed == nil {
		f.closed = map[string]string{}
	}
	f.closed[ref] = "completed"
	return nil
}

func (f *fakeTickets) SetTitle(_ context.Context, ref, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("ticketing down")
	}
	f.retitled = append(f.retitled, ticket{ref: ref, title: title})
	return nil
}

func (f *fakeTickets) Create(_ context.Context, title, body string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return "", errors.New("ticketing down")
	}
	ref := fmt.Sprint(len(f.created) + 1)
	f.created = append(f.created, ticket{ref, title, body})
	return ref, nil
}

func (f *fakeTickets) Comment(_ context.Context, ref, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("ticketing down")
	}
	f.comments = append(f.comments, comment{ref, body})
	return nil
}

func (f *fakeTickets) Name() string { return "fake" }

func (f *fakeTickets) URL(ref string) string { return "https://tickets.example/" + ref }

type harness struct {
	t       *testing.T
	dir     string
	url     string
	store   *store.Store
	log     *audit.Log
	tickets *fakeTickets
	logs    *syncBuffer // the Control plane's log, at every level
	cp      *Server
	now     time.Time
	close   func()
}

func prodAndStaging() []signal.Source {
	return []signal.Source{
		{Kind: "alertmanager", Instance: "prod-am", Tokens: []string{tokenProd}, Location: "prod", Mapping: signal.KubePrometheus},
		{Kind: "alertmanager", Instance: "staging-am", Tokens: []string{tokenStaging}, Location: "staging", Mapping: signal.KubePrometheus},
	}
}

// newHarness starts a Control plane whose state and audit log live in dir.
func newHarness(t *testing.T, dir string, tickets *fakeTickets) *harness {
	t.Helper()
	return start(t, dir, tickets, prodAndStaging(), nil)
}

// start is newHarness with the given Signal sources; wrap, when set, stands
// between the Control plane and its store.
func start(t *testing.T, dir string, tickets *fakeTickets, sources []signal.Source, wrap func(*store.Store) Store) *harness {
	t.Helper()
	return startWith(t, dir, tickets, sources, wrap, nil)
}

// startWith is start with an Investigator built by inv, when set.
func startWith(t *testing.T, dir string, tickets *fakeTickets, sources []signal.Source, wrap func(*store.Store) Store,
	inv func(*store.Store, *audit.Log, Ticketing, *slog.Logger, func() time.Time) *Investigator) *harness {
	t.Helper()
	return startSettling(t, dir, tickets, sources, wrap, inv, 0)
}

// startSettling is startWith with a settle window; the others have none, so
// an Incident is investigated as soon as it opens.
func startSettling(t *testing.T, dir string, tickets *fakeTickets, sources []signal.Source, wrap func(*store.Store) Store,
	inv func(*store.Store, *audit.Log, Ticketing, *slog.Logger, func() time.Time) *Investigator, settle time.Duration) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	log, err := audit.Open(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: dir, store: st, log: log, tickets: tickets, logs: &syncBuffer{}, now: t0.Add(time.Minute)}
	logger := slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var s Store = st
	if wrap != nil {
		s = wrap(st)
	}
	now := func() time.Time { return h.now }
	var investigator *Investigator
	if inv != nil {
		investigator = inv(st, log, tickets, logger, now)
	}
	h.cp = New(alertmanager.New(sources), s, tickets, log, logger, now, investigator, settle)
	srv := httptest.NewServer(h.cp.Handler())
	h.url = srv.URL
	h.close = func() {
		srv.Close()
		h.cp.Wait()
		_ = st.Close()
		_ = log.Close()
	}
	t.Cleanup(h.close)
	return h
}

func (h *harness) post(auth, body string) int {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.url+"/webhook/alertmanager", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// send posts alerts with token and requires a 200.
func (h *harness) send(token string, alerts ...map[string]any) {
	h.t.Helper()
	if code := h.post("Bearer "+token, payload(alerts...)); code != http.StatusOK {
		h.t.Fatalf("status %d, want 200", code)
	}
}

// auditLog verifies the chain and returns its entries.
func (h *harness) auditLog() []audit.Entry {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, "audit.jsonl"))
	if err != nil {
		h.t.Fatal(err)
	}
	if err := audit.Verify(strings.NewReader(string(b))); err != nil {
		h.t.Fatalf("audit chain: %v", err)
	}
	var out []audit.Entry
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(nil, 16<<20) // as audit.Verify: an entry can hold a 64 KiB raw
	for sc.Scan() {
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func ofType(entries []audit.Entry, typ string) []audit.Entry {
	var out []audit.Entry
	for _, e := range entries {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func alert(name, fingerprint string, labels map[string]string) map[string]any {
	l := map[string]string{"alertname": name, "severity": "critical"}
	for k, v := range labels {
		l[k] = v
	}
	return map[string]any{
		"status":       "firing",
		"labels":       l,
		"annotations":  map[string]string{"description": secretNote},
		"startsAt":     t0.Format(time.RFC3339),
		"endsAt":       "0001-01-01T00:00:00Z",
		"generatorURL": "http://prometheus/graph?g0.expr=" + name,
		"fingerprint":  fingerprint,
	}
}

func payload(alerts ...map[string]any) string {
	b, _ := json.Marshal(map[string]any{
		"version": "4", "status": "firing", "receiver": "incident-copilot",
		"groupKey": "{}:{}", "truncatedAlerts": 0, "alerts": alerts,
	})
	return string(b)
}

var orders = map[string]string{"namespace": "demo", "deployment": "orders", "pod": "orders-7d9f8c6b5-x2k4p"}

func TestAlertOpensOneTicket(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	if len(h.tickets.created) != 1 {
		t.Fatalf("%d tickets, want 1", len(h.tickets.created))
	}
	tk := h.tickets.created[0]
	for _, want := range []string{"KubePodCrashLooping", "prod/demo/Deployment/orders"} {
		if !strings.Contains(tk.title, want) {
			t.Errorf("title %q does not name %q", tk.title, want)
		}
	}
	for _, want := range []string{"KubePodCrashLooping", "critical", t0.Format(time.RFC3339), "http://prometheus/graph?g0.expr=KubePodCrashLooping"} {
		if !strings.Contains(tk.body, want) {
			t.Errorf("body does not list %q:\n%s", want, tk.body)
		}
	}
	if strings.Contains(tk.title+tk.body, secretNote) {
		t.Error("ticket contains Alert annotations")
	}

	log := h.auditLog()
	received, decided := ofType(log, "signal.received"), ofType(log, "triage.decision")
	if len(received) != 1 || len(decided) != 1 {
		t.Fatalf("audit: %d signal.received, %d triage.decision, want 1 each", len(received), len(decided))
	}
	if received[0].Incident == 0 || decided[0].Incident != received[0].Incident {
		t.Errorf("audit Incident ids: received %d, decision %d", received[0].Incident, decided[0].Incident)
	}
	var sig signal.Signal
	if err := json.Unmarshal(received[0].Data, &sig); err != nil {
		t.Fatal(err)
	}
	if sig.Key != "prod-am/aaa" || sig.Source.Instance != "prod-am" || !sig.ReceivedAt.Equal(h.now) {
		t.Errorf("audited Signal: key %q source %v receivedAt %v", sig.Key, sig.Source, sig.ReceivedAt)
	}
	if !strings.Contains(string(decided[0].Data), `"open"`) {
		t.Errorf("decision is not open: %s", decided[0].Data)
	}
	if len(ofType(log, "ticket.created")) != 1 {
		t.Error("ticket creation not audited")
	}
}

func TestSameTargetJoinsIncident(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.send(tokenProd, alert("KubeDeploymentReplicasMismatch", "bbb", map[string]string{"namespace": "demo", "deployment": "orders"}))

	if len(h.tickets.created) != 1 {
		t.Fatalf("%d tickets, want 1", len(h.tickets.created))
	}
	if len(h.tickets.comments) != 1 || h.tickets.comments[0].ref != h.tickets.created[0].ref {
		t.Fatalf("comments %+v, want one on ticket %s", h.tickets.comments, h.tickets.created[0].ref)
	}
	if c := h.tickets.comments[0].body; !strings.Contains(c, "KubeDeploymentReplicasMismatch") || strings.Contains(c, secretNote) {
		t.Errorf("join comment: %q", c)
	}
	decided := ofType(h.auditLog(), "triage.decision")
	if len(decided) != 2 || decided[1].Incident != decided[0].Incident || !strings.Contains(string(decided[1].Data), `"join"`) {
		t.Errorf("audit decisions: %+v", decided)
	}
}

func TestRepeatNoticeChangesNoTicket(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	a := alert("KubePodCrashLooping", "aaa", orders)
	h.send(tokenProd, a)
	h.now = h.now.Add(5 * time.Minute)
	h.send(tokenProd, a)

	if len(h.tickets.created) != 1 || len(h.tickets.comments) != 0 {
		t.Errorf("%d tickets, %d comments, want 1 and 0", len(h.tickets.created), len(h.tickets.comments))
	}
	if d := ofType(h.auditLog(), "triage.decision"); len(d) != 2 || !strings.Contains(string(d[1].Data), `"repeat"`) {
		t.Errorf("audit decisions: %+v", d)
	}
}

func TestDifferentTargetsOpenSeparateIncidents(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd,
		alert("KubePodCrashLooping", "aaa", orders),
		alert("KubePodCrashLooping", "ccc", map[string]string{"namespace": "demo", "deployment": "inventory"}),
	)
	// Same namespace and Deployment, but another Signal source's Location.
	h.send(tokenStaging, alert("KubePodCrashLooping", "aaa", orders))

	if len(h.tickets.created) != 3 || len(h.tickets.comments) != 0 {
		t.Fatalf("%d tickets, %d comments, want 3 and 0", len(h.tickets.created), len(h.tickets.comments))
	}
	for i, want := range []string{"prod/demo/Deployment/orders", "prod/demo/Deployment/inventory", "staging/demo/Deployment/orders"} {
		if !strings.Contains(h.tickets.created[i].title, want) {
			t.Errorf("ticket %d title %q, want %q", i, h.tickets.created[i].title, want)
		}
	}
}

func TestPodOnlyAlertHasNoTarget(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd, alert("KubePodNotReady", "ppp", map[string]string{"namespace": "demo", "pod": "orders-7d9f8c6b5-x2k4p"}))

	if len(h.tickets.created) != 1 {
		t.Fatalf("%d tickets, want 1", len(h.tickets.created))
	}
	tk := h.tickets.created[0]
	if tk.title != "[critical] KubePodNotReady from prod-am (no Target)" {
		t.Errorf("title %q does not name the Signal and its source", tk.title)
	}
	if strings.Contains(tk.title+tk.body, "Deployment") {
		t.Errorf("a Target was derived from a pod name: %q\n%s", tk.title, tk.body)
	}
	var sig signal.Signal
	if err := json.Unmarshal(ofType(h.auditLog(), "signal.received")[0].Data, &sig); err != nil {
		t.Fatal(err)
	}
	if sig.Target != nil {
		t.Errorf("Signal has Target %+v, want none", *sig.Target)
	}
}

func TestNoTargetSeriesOfOneRuleShareATicket(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd,
		alert("PrometheusMissingRuleEvaluations", "g1", map[string]string{"namespace": "monitoring", "rule_group": "a"}),
		alert("PrometheusMissingRuleEvaluations", "g2", map[string]string{"namespace": "monitoring", "rule_group": "b"}),
	)

	if len(h.tickets.created) != 1 || len(h.tickets.comments) != 1 {
		t.Fatalf("%d tickets, %d comments, want 1 and 1", len(h.tickets.created), len(h.tickets.comments))
	}
}

func TestUnauthenticatedRequestIsRejected(t *testing.T) {
	tests := []struct{ name, auth string }{
		{"missing", ""},
		{"wrong token", "Bearer not-the-token"},
		{"empty token", "Bearer "},
		{"wrong scheme", "Basic " + tokenProd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, t.TempDir(), &fakeTickets{})
			if code := h.post(tt.auth, payload(alert("KubePodCrashLooping", "aaa", orders))); code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
			if len(h.tickets.created) != 0 {
				t.Error("ticket created for an unauthenticated request")
			}
			log := h.auditLog()
			if len(log) != 1 || log[0].Type != "auth.rejected" {
				t.Fatalf("audit %+v, want one auth.rejected", log)
			}
			if strings.Contains(string(log[0].Data), "not-the-token") {
				t.Error("audit records the presented token")
			}
		})
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	tickets := &fakeTickets{}
	h := newHarness(t, dir, tickets)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.close()

	h = newHarness(t, dir, tickets)
	h.send(tokenProd, alert("KubeDeploymentReplicasMismatch", "bbb", orders))
	if len(tickets.created) != 1 || len(tickets.comments) != 1 {
		t.Errorf("after restart: %d tickets, %d comments, want 1 and 1", len(tickets.created), len(tickets.comments))
	}
	h.auditLog() // still one valid chain
}

func TestTicketFailureIsRetried(t *testing.T) {
	tickets := &fakeTickets{fail: true}
	h := newHarness(t, t.TempDir(), tickets)
	a := alert("KubePodCrashLooping", "aaa", orders)
	if code := h.post("Bearer "+tokenProd, payload(a)); code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 so Alertmanager retries", code)
	}

	tickets.fail = false
	h.send(tokenProd, a) // the retry is a repeat notice
	if len(tickets.created) != 1 {
		t.Errorf("%d tickets after retry, want 1", len(tickets.created))
	}
}

func TestJoinCommentFailureIsRetried(t *testing.T) {
	tickets := &fakeTickets{}
	h := newHarness(t, t.TempDir(), tickets)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))

	tickets.fail = true
	join := alert("KubeDeploymentReplicasMismatch", "bbb", orders)
	if code := h.post("Bearer "+tokenProd, payload(join)); code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 so Alertmanager retries", code)
	}

	tickets.fail = false
	h.send(tokenProd, join)
	if len(tickets.created) != 1 || len(tickets.comments) != 1 {
		t.Errorf("after retry: %d tickets, %d comments, want 1 and 1", len(tickets.created), len(tickets.comments))
	}
}

func TestBadAlertInBatchIsDropped(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd, alert("NoFingerprint", "", orders), alert("KubePodCrashLooping", "aaa", orders))

	if len(h.tickets.created) != 1 || !strings.Contains(h.tickets.created[0].title, "KubePodCrashLooping") {
		t.Errorf("tickets %+v, want one for the good alert", h.tickets.created)
	}
	if len(ofType(h.auditLog(), "signal.dropped")) != 1 {
		t.Error("dropped alert not audited")
	}
}

func TestUnparseableBody(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	if code := h.post("Bearer "+tokenProd, "{not json"); code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", code)
	}
	if len(ofType(h.auditLog(), "request.rejected")) != 1 {
		t.Error("rejected body not audited")
	}
}

func TestResolvedForUnknownKeyIsAuditedAndDropped(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	a := alert("KubePodCrashLooping", "aaa", orders)
	a["status"] = "resolved"
	h.send(tokenProd, a)

	if len(h.tickets.created) != 0 {
		t.Error("ticket created for a resolved Signal")
	}
	d := ofType(h.auditLog(), "triage.decision")
	if len(d) != 1 || !strings.Contains(string(d[0].Data), `"drop"`) || !strings.Contains(string(d[0].Data), "unknown key") {
		t.Errorf("audit decisions %+v, want one drop for an unknown key", d)
	}
}

// failingStore fails every read of the Incidents.
type failingStore struct{ *store.Store }

func (failingStore) Incidents(context.Context) ([]triage.Incident, error) {
	return nil, errors.New("disk I/O error")
}

func TestStoreFailureIsRetried(t *testing.T) {
	h := start(t, t.TempDir(), &fakeTickets{}, prodAndStaging(), func(st *store.Store) Store { return failingStore{st} })
	if code := h.post("Bearer "+tokenProd, payload(alert("KubePodCrashLooping", "aaa", orders))); code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 so Alertmanager retries", code)
	}
	if len(h.tickets.created) != 0 {
		t.Error("ticket created despite the store failure")
	}
}

func TestTwoTokensAreValidDuringRotation(t *testing.T) {
	const old, next = "old-token", "next-token"
	withTokens := func(tokens ...string) []signal.Source {
		return []signal.Source{{Kind: "alertmanager", Instance: "prod-am", Tokens: tokens, Location: "prod", Mapping: signal.KubePrometheus}}
	}
	body := payload(alert("KubePodCrashLooping", "aaa", orders))

	h := start(t, t.TempDir(), &fakeTickets{}, withTokens(old, next), nil)
	for _, tok := range []string{old, next} {
		if code := h.post("Bearer "+tok, body); code != http.StatusOK {
			t.Errorf("token %s: status %d, want 200", tok, code)
		}
	}
	for _, tt := range []struct{ kept, removed string }{{next, old}, {old, next}} {
		h := start(t, t.TempDir(), &fakeTickets{}, withTokens(tt.kept), nil)
		if code := h.post("Bearer "+tt.removed, body); code != http.StatusUnauthorized {
			t.Errorf("removed token %s: status %d, want 401", tt.removed, code)
		}
		if code := h.post("Bearer "+tt.kept, body); code != http.StatusOK {
			t.Errorf("kept token %s: status %d, want 200", tt.kept, code)
		}
	}
}

func TestBodyOverOneMiBIsRejected(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	a := alert("KubePodCrashLooping", "aaa", orders)
	a["annotations"] = map[string]string{"description": ""}
	small := payload(a)
	// Pad the annotation so the whole body is exactly 1 MiB, then one byte more.
	a["annotations"] = map[string]string{"description": strings.Repeat("x", 1<<20-len(small))}
	exact := payload(a)
	if len(exact) != 1<<20 {
		t.Fatalf("test payload is %d bytes, want 1 MiB", len(exact))
	}
	a["annotations"] = map[string]string{"description": strings.Repeat("x", 1<<20-len(small)+1)}

	if code := h.post("Bearer "+tokenProd, payload(a)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("1 MiB + 1 byte: status %d, want 413", code)
	}
	if len(h.tickets.created) != 0 {
		t.Error("ticket created from an oversized body")
	}
	if r := ofType(h.auditLog(), "request.rejected"); len(r) != 1 || !strings.Contains(string(r[0].Data), "prod-am") {
		t.Errorf("audit request.rejected %+v, want one naming the source", r)
	}
	if code := h.post("Bearer "+tokenProd, exact); code != http.StatusOK {
		t.Errorf("exactly 1 MiB: status %d, want 200", code)
	}
}

func TestOversizedValuesAreCut(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	a := alert("KubePodCrashLooping", "aaa", map[string]string{"namespace": "demo", "deployment": "orders", "image": strings.Repeat("l", 5<<10)})
	a["annotations"] = map[string]string{"description": strings.Repeat("a", 100<<10)}
	h.send(tokenProd, a, alert("KubePodCrashLooping", "bbb", orders))

	var sigs []signal.Signal
	for _, e := range ofType(h.auditLog(), "signal.received") {
		var sig signal.Signal
		if err := json.Unmarshal(e.Data, &sig); err != nil {
			t.Fatal(err)
		}
		sigs = append(sigs, sig)
	}
	if len(sigs) != 2 {
		t.Fatalf("%d Signals, want 2", len(sigs))
	}
	big, small := sigs[0], sigs[1]
	if n := len(big.Labels["image"]); n != 4<<10 {
		t.Errorf("label value is %d bytes, want 4 KiB", n)
	}
	if n := len(big.Annotations["description"]); n != 4<<10 {
		t.Errorf("annotation value is %d bytes, want 4 KiB", n)
	}
	if !big.Truncated {
		t.Error("cut Signal is not marked truncated")
	}
	if n := len(big.Raw); n > 64<<10 {
		t.Errorf("raw is %d bytes, want at most 64 KiB", n)
	}
	if small.Truncated || !strings.Contains(string(small.Raw), `"fingerprint":"bbb"`) {
		t.Errorf("Signal within bounds changed: truncated %v, raw %s", small.Truncated, small.Raw)
	}
}

func TestTruncatedAlertsAreAudited(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	if n := len(ofType(h.auditLog(), "request.truncated")); n != 0 {
		t.Fatalf("%d request.truncated for truncatedAlerts 0, want none", n)
	}

	body := strings.Replace(payload(alert("KubePodCrashLooping", "bbb", orders)), `"truncatedAlerts":0`, `"truncatedAlerts":3`, 1)
	if code := h.post("Bearer "+tokenProd, body); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	tr := ofType(h.auditLog(), "request.truncated")
	if len(tr) != 1 || !strings.Contains(string(tr[0].Data), `"truncatedAlerts":3`) || !strings.Contains(string(tr[0].Data), "prod-am") {
		t.Errorf("audit request.truncated %+v, want one with the count and source", tr)
	}
}

func TestHAPairDuplicateIsOneIncident(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	body := payload(alert("KubePodCrashLooping", "aaa", orders))
	first := h.now
	if code := h.post("Bearer "+tokenProd, body); code != http.StatusOK {
		t.Fatalf("first member: status %d", code)
	}
	h.now = h.now.Add(2 * time.Second)
	if code := h.post("Bearer "+tokenProd, body); code != http.StatusOK {
		t.Fatalf("second member: status %d", code)
	}

	open, err := h.store.Incidents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || len(open[0].Members) != 1 {
		t.Fatalf("open Incidents %+v, want one with one member", open)
	}
	if m := open[0].Members[0]; !m.FirstSeen.Equal(first) || !m.LastSeen.Equal(h.now) {
		t.Errorf("member first-seen %v last-seen %v, want %v and %v", m.FirstSeen, m.LastSeen, first, h.now)
	}
	if len(h.tickets.created) != 1 || len(h.tickets.comments) != 0 {
		t.Errorf("%d tickets, %d comments, want 1 and 0", len(h.tickets.created), len(h.tickets.comments))
	}
}
