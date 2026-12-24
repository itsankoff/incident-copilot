package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/store"
)

// stepLLM answers each request with an empty RCA once the test releases it.
type stepLLM struct {
	asked   chan string   // each request's brief
	release chan struct{} // one receive lets one request answer
}

func newStepLLM() *stepLLM {
	return &stepLLM{asked: make(chan string, 16), release: make(chan struct{}, 16)}
}

func (m *stepLLM) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	m.asked <- req.Messages[1].Content
	select {
	case <-m.release:
		resp := submit(RCA{Confidence: Confidence{Level: "low"}})
		resp.Model = "vendor/model"
		return resp, nil
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

// brief waits for the next investigation to ask the LLM.
func (m *stepLLM) brief(t *testing.T) string {
	t.Helper()
	select {
	case b := <-m.asked:
		return b
	case <-time.After(5 * time.Second):
		t.Fatal("no investigation asked the LLM")
		return ""
	}
}

// settling starts a Control plane on dir with model and settle window settle.
func settling(t *testing.T, dir string, tickets *fakeTickets, model llm.Client, settle time.Duration) *harness {
	t.Helper()
	return settlingOn(t, dir, tickets, model, settle, nil)
}

// settlingOn is settling with wrap between the Control plane and its store.
func settlingOn(t *testing.T, dir string, tickets *fakeTickets, model llm.Client, settle time.Duration, wrap func(*store.Store) Store) *harness {
	t.Helper()
	return startSettling(t, dir, tickets, prodAndStaging(), wrap, func(_ *store.Store, log *audit.Log, tickets Ticketing, logger *slog.Logger, now func() time.Time) *Investigator {
		ev := NewEvidence([]Location{{Name: "prod", Environment: "production", Token: "x"}}, &fakeLink{}, log, now)
		return NewInvestigator(model, "openrouter/free", testBudget, ev, Remediation{}, tickets, log, logger, now)
	}, settle)
}

func (h *harness) startDue() {
	h.t.Helper()
	if err := h.cp.StartDue(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) rcasOn(ref string) int {
	n := 0
	for _, c := range h.tickets.commentsOn(ref) {
		if strings.Contains(c, "Root-cause analysis") {
			n++
		}
	}
	return n
}

// started returns the re-investigation number of each investigation started.
func started(t *testing.T, log []audit.Entry) []int {
	t.Helper()
	var out []int
	for _, e := range ofType(log, "investigation.started") {
		var d struct{ Reinvestigation *int }
		if err := json.Unmarshal(e.Data, &d); err != nil || d.Reinvestigation == nil {
			t.Fatalf("investigation.started %s (err %v), want its re-investigation number", e.Data, err)
		}
		out = append(out, *d.Reinvestigation)
	}
	return out
}

// effects returns what each audited triage decision did to its Incident's
// investigations.
func effects(t *testing.T, log []audit.Entry) string {
	t.Helper()
	var out []string
	for _, e := range ofType(log, "triage.decision") {
		var d struct{ Investigation string }
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d.Investigation)
	}
	return strings.Join(out, ",")
}

func TestSettleWindowZeroInvestigatesWithTheAlert(t *testing.T) {
	model := newStepLLM()
	h := settling(t, t.TempDir(), &fakeTickets{}, model, 0)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	model.brief(t)
	model.release <- struct{}{}
	h.cp.Wait()
	if n := h.rcasOn("1"); n != 1 {
		t.Errorf("%d RCAs, want 1", n)
	}
}

func TestTheFirstInvestigationWaitsForTheSettleWindow(t *testing.T) {
	model := newStepLLM()
	h := settling(t, t.TempDir(), &fakeTickets{}, model, 30*time.Second)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.now = h.now.Add(29 * time.Second)
	h.send(tokenProd, alert("OrdersErrorRate", "bbb", orders))
	h.startDue()
	h.cp.Wait()
	if n := len(ofType(h.auditLog(), "investigation.started")); n != 0 {
		t.Fatalf("%d investigations inside the settle window, want 0", n)
	}

	h.now = h.now.Add(time.Second)
	h.startDue()
	if b := model.brief(t); !strings.Contains(b, "KubePodCrashLooping") || !strings.Contains(b, "OrdersErrorRate") {
		t.Errorf("the investigation was not given both Signals: %s", b)
	}
	model.release <- struct{}{}
	h.cp.Wait()
	h.startDue()
	h.cp.Wait()

	log := h.auditLog()
	if s := started(t, log); len(s) != 1 || s[0] != 0 {
		t.Errorf("investigations %v, want one that is no re-investigation", s)
	}
	if e := effects(t, log); e != "first,feeds" {
		t.Errorf("audited effects %q, want first,feeds", e)
	}
}

func TestReinvestigationsAppendToTheSameTicketUpToTheLimit(t *testing.T) {
	model := newStepLLM()
	h := settling(t, t.TempDir(), &fakeTickets{}, model, 0)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	model.brief(t)
	// Three Signals during the running investigation: one follow-up of all.
	for _, a := range []string{"JoinA", "JoinB", "JoinC"} {
		h.send(tokenProd, alert(a, a, orders))
	}
	if len(model.asked) != 0 {
		t.Fatal("a second investigation ran beside the first")
	}
	model.release <- struct{}{}
	if b := model.brief(t); !strings.Contains(b, "JoinA") || !strings.Contains(b, "JoinC") {
		t.Errorf("the follow-up was not given every Signal: %s", b)
	}
	model.release <- struct{}{}
	h.cp.Wait()

	for _, a := range []string{"JoinD", "JoinE"} {
		h.send(tokenProd, alert(a, a, orders))
		model.brief(t)
		model.release <- struct{}{}
		h.cp.Wait()
	}
	h.send(tokenProd, alert("JoinF", "JoinF", orders)) // the 4th re-investigation
	h.cp.Wait()

	if len(h.tickets.created) != 1 || h.rcasOn("1") != 4 {
		t.Errorf("%d tickets, %d RCAs on the first; want 1 and 4", len(h.tickets.created), h.rcasOn("1"))
	}
	last := h.tickets.comments[len(h.tickets.comments)-1].body
	if !strings.Contains(last, "Signal joined: `JoinF`") || !strings.Contains(last, "limit of 3 re-investigations") {
		t.Errorf("last comment %q, want a note that JoinF joined and is not investigated", last)
	}
	log := h.auditLog()
	if s := started(t, log); len(s) != 4 || s[3] != 3 {
		t.Errorf("investigations %v, want 0 to 3", s)
	}
	if e := effects(t, log); e != "first,again,feeds,feeds,again,again,limited" {
		t.Errorf("audited effects %q", e)
	}
}

func TestARestartRunsTheInterruptedInvestigationAgain(t *testing.T) {
	for _, how := range []string{"stopped", "killed"} {
		t.Run(how, func(t *testing.T) {
			dir, tickets, model := t.TempDir(), &fakeTickets{}, newStepLLM()
			h := settling(t, dir, tickets, model, 0)
			h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
			model.brief(t)
			if how == "stopped" {
				h.cp.Stop()
				h.close()
				if n := len(tickets.commentsOn("1")); n != 0 {
					t.Fatalf("%d comments from the interrupted investigation, want 0", n)
				}
			} else {
				// A killed process leaves its files as they are on disk.
				dir, model = copyFiles(t, dir), newStepLLM()
				t.Cleanup(h.cp.Stop)
			}

			h2 := settling(t, dir, tickets, model, 0)
			h2.now = h.now.Add(time.Minute)
			if err := h2.cp.Resume(context.Background()); err != nil {
				t.Fatal(err)
			}
			h2.startDue()
			model.brief(t)
			model.release <- struct{}{}
			h2.cp.Wait()
			if n := h2.rcasOn("1"); n != 1 {
				t.Errorf("%d RCAs after the restart, want 1", n)
			}
			log := h2.auditLog()
			if n := len(ofType(log, "investigation.interrupted")); n != 1 {
				t.Errorf("%d investigation.interrupted, want 1", n)
			}

			for _, a := range []string{"JoinA", "JoinB", "JoinC"} {
				h2.send(tokenProd, alert(a, a, orders))
				model.brief(t)
				model.release <- struct{}{}
				h2.cp.Wait()
			}
			if s := started(t, h2.auditLog()); len(s) != 5 || s[1] != 0 || s[4] != 3 {
				t.Errorf("investigations %v, want the first twice, then 3 re-investigations", s)
			}
		})
	}
}

// flakyStore refuses changes while broken.
type flakyStore struct {
	*store.Store
	broken atomic.Bool
}

func (f *flakyStore) Begin(ctx context.Context) (*store.Tx, error) {
	if f.broken.Load() {
		return nil, errors.New("disk full")
	}
	return f.Store.Begin(ctx)
}

func TestAnInvestigationWhoseEndIsNotStoredDoesNotBlockTheNext(t *testing.T) {
	model, flaky := newStepLLM(), &flakyStore{}
	h := settlingOn(t, t.TempDir(), &fakeTickets{}, model, 0, func(st *store.Store) Store { flaky.Store = st; return flaky })
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	model.brief(t)
	flaky.broken.Store(true)
	model.release <- struct{}{}
	h.cp.Wait()
	flaky.broken.Store(false)

	h.send(tokenProd, alert("JoinA", "JoinA", orders))
	model.brief(t)
	model.release <- struct{}{}
	h.cp.Wait()
	if s := started(t, h.auditLog()); len(s) != 2 || s[1] != 1 {
		t.Errorf("investigations %v, want the first and one re-investigation", s)
	}
}

func TestStopInterruptsWhileATicketCallHangs(t *testing.T) {
	tickets, model := &fakeTickets{}, newStepLLM()
	h := settling(t, t.TempDir(), tickets, model, 0)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	model.brief(t)

	hanging, answer := make(chan struct{}), make(chan struct{})
	tickets.mu.Lock()
	tickets.onState = func() { hanging <- struct{}{}; <-answer }
	tickets.mu.Unlock()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		h.post("Bearer "+tokenProd, payload(alert("JoinA", "JoinA", orders)))
	}()
	<-hanging
	stopped := make(chan struct{})
	go func() { h.cp.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("Stop waited for the ticketing system")
	}
	close(answer)
	<-sent
	<-stopped
	if n := len(ofType(h.auditLog(), "investigation.cancelled")); n != 1 {
		t.Errorf("%d investigation.cancelled, want 1", n)
	}
}

func copyFiles(t *testing.T, dir string) string {
	t.Helper()
	to := t.TempDir()
	for _, f := range []string{"state.db", "audit.jsonl"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return to
}

func TestATicketClosedInTheSettleWindowIsNotInvestigated(t *testing.T) {
	model := newStepLLM()
	h := settling(t, t.TempDir(), &fakeTickets{}, model, 30*time.Second)
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.tickets.closeByHuman("1", "not_planned")
	h.now = h.now.Add(time.Minute)
	h.startDue()
	h.cp.Wait()

	log := h.auditLog()
	if n := len(ofType(log, "investigation.started")); n != 0 {
		t.Errorf("%d investigations of a closed ticket, want 0", n)
	}
	if d := decisions(t, log); strings.Join(d, ",") != "open,close" {
		t.Errorf("decisions %v, want open, close", d)
	}
}

func TestWithoutAnLLMSignalsUseUpNoReinvestigations(t *testing.T) {
	h := newHarness(t, t.TempDir(), &fakeTickets{})
	for _, a := range []string{"A", "B", "C", "D", "E", "F"} {
		h.send(tokenProd, alert(a, a, orders))
	}
	for _, c := range h.tickets.commentsOn("1") {
		if strings.Contains(c, "investigat") {
			t.Errorf("comment %q mentions investigations, and there are none", c)
		}
	}
	if e := effects(t, h.auditLog()); strings.Trim(e, ",") != "" {
		t.Errorf("audited effects %q, want none", e)
	}
}
