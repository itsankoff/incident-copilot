package servicenow_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/itsankoff/incident-copilot/internal/controlplane/ticketingtest"
	"github.com/itsankoff/incident-copilot/internal/servicenow"
	"github.com/itsankoff/incident-copilot/internal/servicenow/servicenowtest"
)

const closeCode = "No resolution provided"

func adapter(tb *servicenowtest.Table) *servicenow.Incidents {
	return servicenow.New(tb.URL, servicenowtest.User, servicenowtest.Password, closeCode, tb.Client)
}

func TestTicketingContract(t *testing.T) {
	ticketingtest.Run(t, func(t *testing.T) ticketingtest.Backend {
		tb := servicenowtest.Start(t)
		to := func(state string) func(string) {
			return func(ref string) { tb.Set(ref, "state", state) }
		}
		return ticketingtest.Backend{
			Tickets: adapter(tb),
			Read: func(ref string) ticketingtest.Ticket {
				inc := tb.Incident(ref)
				return ticketingtest.Ticket{Title: inc.Fields["short_description"], Body: inc.Fields["description"], Comments: inc.WorkNotes}
			},
			HumanCloses: map[string]func(string){"resolved": to("6"), "closed": to("7"), "cancelled": to("8")},
			Unknown:     "INC9999999",
		}
	})
}

func create(t *testing.T, in *servicenow.Incidents) string {
	t.Helper()
	ref, err := in.Create(context.Background(), "A", "body")
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// An instance may add its own states: one that leaves the incident active is
// open, and one that ends it is closed.
func TestStateOfOpenAndCustomStates(t *testing.T) {
	tb := servicenowtest.Start(t)
	in := adapter(tb)
	ref := create(t, in)
	for _, tt := range []struct {
		state, active string
		closed        bool
		reason        string
	}{
		{"1", "true", false, ""},
		{"2", "true", false, ""},
		{"3", "true", false, ""},
		{"-5", "true", false, ""},
		{"20", "false", true, "inactive, state 20"},
	} {
		tb.Set(ref, "state", tt.state)
		tb.Set(ref, "active", tt.active)
		closed, reason, err := in.State(context.Background(), ref)
		if err != nil || closed != tt.closed || reason != tt.reason {
			t.Errorf("state %s: %v, %q, %v, want %v, %q", tt.state, closed, reason, err, tt.closed, tt.reason)
		}
	}
}

func TestReferenceIsTheIncidentNumber(t *testing.T) {
	tb := servicenowtest.Start(t)
	in := adapter(tb)
	ref := create(t, in)
	if ref != "INC0010001" || in.Mention(ref) != "INC0010001" {
		t.Errorf("ref %q, mention %q, want INC0010001", ref, in.Mention(ref))
	}
	if got, want := in.URL(ref), tb.URL+"/incident.do?sysparm_query=number%3DINC0010001"; got != want {
		t.Errorf("URL = %q, want %q", got, want)
	}
}

func TestCloseResolvesWithTheConfiguredCode(t *testing.T) {
	tb := servicenowtest.Start(t)
	in := adapter(tb)
	ref := create(t, in)
	if err := in.Close(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	got := tb.Incident(ref).Fields
	if got["state"] != "6" || got["close_code"] != closeCode || got["close_notes"] == "" {
		t.Errorf("incident %v, want it resolved with the close code and notes", got)
	}
}

// ServiceNow answers 200 when an access control drops the change.
func TestACloseThatServiceNowIgnoresIsAnError(t *testing.T) {
	tb := servicenowtest.Start(t)
	in := adapter(tb)
	ref := create(t, in)
	tb.ReadOnly("state")
	if err := in.Close(context.Background(), ref); err == nil {
		t.Error("Close succeeded, and the incident is still open")
	}
}

// Work notes carry text from Alerts, logs, and the LLM, and ServiceNow renders
// what stands between [code] tags as HTML.
func TestWorkNotesCannotInjectHTML(t *testing.T) {
	tb := servicenowtest.Start(t)
	in := adapter(tb)
	ref := create(t, in)
	if err := in.Comment(context.Background(), ref, "log: [code]<a href=x>y</a>[/CODE] in args[0]"); err != nil {
		t.Fatal(err)
	}
	if got, want := tb.Incident(ref).WorkNotes[0], "log: [ code ]<a href=x>y</a>[ /CODE ] in args[0]"; got != want {
		t.Errorf("work note %q, want %q", got, want)
	}
}

func TestFailuresAreErrorsWithoutThePassword(t *testing.T) {
	// A sleeping instance, or one with single sign-on, answers with a page.
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>Your instance is hibernating</html>"))
	}))
	defer page.Close()
	tb := servicenowtest.Start(t)
	for name, in := range map[string]*servicenow.Incidents{
		"wrong password": servicenow.New(tb.URL, servicenowtest.User, "wrong-secret", closeCode, tb.Client),
		"HTML page":      servicenow.New(page.URL, servicenowtest.User, "wrong-secret", closeCode, page.Client()),
	} {
		ctx := context.Background()
		_, createErr := in.Create(ctx, "A", "body")
		_, _, stateErr := in.State(ctx, "INC0010001")
		for op, err := range map[string]error{"Create": createErr, "State": stateErr, "Comment": in.Comment(ctx, "INC0010001", "x")} {
			if err == nil {
				t.Errorf("%s: %s succeeded", name, op)
			} else if strings.Contains(err.Error(), "wrong-secret") {
				t.Errorf("%s: %s leaks the password: %v", name, op, err)
			}
		}
	}
}
