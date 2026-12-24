package github_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/itsankoff/incident-copilot/internal/controlplane/ticketingtest"
	"github.com/itsankoff/incident-copilot/internal/github"
)

func TestTicketingContract(t *testing.T) {
	ticketingtest.Run(t, func(t *testing.T) ticketingtest.Backend {
		type issue struct {
			fields   map[string]string
			comments []string
		}
		var mu sync.Mutex
		var issues []*issue
		find := func(ref string) *issue {
			if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(issues) {
				return issues[n-1]
			}
			return nil
		}
		// onIssue serves one existing issue, with the request's body.
		onIssue := func(status int, fn func(is *issue, in map[string]string)) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				is := find(r.PathValue("n"))
				if is == nil {
					http.NotFound(w, r)
					return
				}
				var in map[string]string
				_ = json.NewDecoder(r.Body).Decode(&in)
				fn(is, in)
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(is.fields)
			}
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /repos/o/r/issues", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			in := map[string]string{"state": "open"}
			_ = json.NewDecoder(r.Body).Decode(&in)
			issues = append(issues, &issue{fields: in})
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"number":%d}`, len(issues))
		})
		mux.HandleFunc("GET /repos/o/r/issues/{n}", onIssue(http.StatusOK, func(*issue, map[string]string) {}))
		mux.HandleFunc("PATCH /repos/o/r/issues/{n}", onIssue(http.StatusOK, func(is *issue, in map[string]string) {
			for k, v := range in {
				is.fields[k] = v
			}
		}))
		mux.HandleFunc("POST /repos/o/r/issues/{n}/comments", onIssue(http.StatusCreated, func(is *issue, in map[string]string) {
			is.comments = append(is.comments, in["body"])
		}))
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		closeAs := func(reason string) func(string) {
			return func(ref string) {
				mu.Lock()
				defer mu.Unlock()
				f := find(ref).fields
				f["state"], f["state_reason"] = "closed", reason
			}
		}
		return ticketingtest.Backend{
			Tickets: github.New(srv.URL, "o/r", "tok", srv.Client()),
			Read: func(ref string) ticketingtest.Ticket {
				mu.Lock()
				defer mu.Unlock()
				is := find(ref)
				return ticketingtest.Ticket{Title: is.fields["title"], Body: is.fields["body"], Comments: is.comments}
			},
			HumanCloses: map[string]func(string){"completed": closeAs("completed"), "not_planned": closeAs("not_planned")},
			Unknown:     "99",
		}
	})
}
