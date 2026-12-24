package controlplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/servicenow"
	"github.com/itsankoff/incident-copilot/internal/servicenow/servicenowtest"
	"github.com/itsankoff/incident-copilot/internal/store"
)

// A human cancels the ServiceNow incident while the investigation runs: the
// work stops, nothing more is written there, and a later Signal opens a
// recurrence that names the cancelled incident by its number.
func TestCancellingInServiceNowStopsWorkOnTheIncident(t *testing.T) {
	table := servicenowtest.Start(t)
	tickets := servicenow.New(table.URL, servicenowtest.User, servicenowtest.Password, "No resolution provided", table.Client)
	model := &blockingLLM{started: make(chan struct{})}
	h := startWith(t, t.TempDir(), tickets, prodAndStaging(), nil, func(_ *store.Store, log *audit.Log, tickets Ticketing, logger *slog.Logger, now func() time.Time) *Investigator {
		ev := NewEvidence([]Location{{Name: "prod", Environment: "production", Token: "x"}}, &fakeLink{}, log, now)
		return NewInvestigator(model, "openrouter/free", testBudget, ev, Remediation{}, tickets, log, logger, now)
	})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	select {
	case <-model.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the investigation never asked the LLM")
	}
	const ref = "INC0010001"
	if got := table.Incident(ref).Fields["short_description"]; got != "[critical] KubePodCrashLooping on prod/demo/Deployment/orders" {
		t.Fatalf("incident title %q", got)
	}

	// Approval stays out of ServiceNow: a work note changes nothing.
	table.Set(ref, "work_notes", "/approve")
	h.sweep()
	if n := len(ofType(h.auditLog(), "triage.decision")); n != 1 {
		t.Fatalf("%d triage decisions after a work note, want only the open", n)
	}

	table.Set(ref, "state", "8")
	h.sweep()
	h.cp.Wait() // returns only once the cancelled investigation has stopped

	log := h.auditLog()
	cancelled := ofType(log, "investigation.cancelled")
	if len(cancelled) != 1 || cancelled[0].Incident != 1 || !strings.Contains(string(cancelled[0].Data), "closed by a human (ticket INC0010001, cancelled)") {
		t.Fatalf("investigation.cancelled %+v, want one saying why", cancelled)
	}
	if d := decisions(t, log); strings.Join(d, ",") != "open,close" {
		t.Errorf("decisions %v", d)
	}
	if notes := table.Incident(ref).WorkNotes; len(notes) != 1 {
		t.Errorf("work notes on the cancelled incident: %q, want only the human's", notes)
	}

	model.started = make(chan struct{})
	h.send(tokenProd, alert("KubeDeploymentReplicasMismatch", "bbb", orders))
	if n := table.Len(); n != 2 {
		t.Fatalf("%d ServiceNow incidents, want a recurrence", n)
	}
	if b := table.Incident("INC0010002").Fields["description"]; !strings.Contains(b, "**Recurrence of:** Incident 1, ticket INC0010001\n") {
		t.Errorf("recurrence does not name the earlier incident:\n%s", b)
	}
	table.Set("INC0010002", "state", "6") // ends the second investigation
	h.sweep()
}
