// Package servicenowtest is a fake ServiceNow instance: the part of the Table
// API's incident table that the ServiceNow ticketing adapter uses.
package servicenowtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The one account the fake knows.
const (
	User     = "incident-copilot"
	Password = "fake-password"
)

// Incident is one record. WorkNotes are its journal entries, oldest first.
type Incident struct {
	Fields    map[string]string
	WorkNotes []string
}

// Table is the incident table.
type Table struct {
	URL    string
	Client *http.Client

	mu        sync.Mutex
	incidents []*Incident
	readOnly  map[string]bool
}

// Start serves an empty incident table until the test ends.
func Start(t *testing.T) *Table {
	t.Helper()
	tb := &Table{readOnly: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/now/table/incident", tb.create)
	mux.HandleFunc("GET /api/now/table/incident", tb.query)
	mux.HandleFunc("PATCH /api/now/table/incident/{id}", tb.update)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != User || p != Password {
			fail(w, http.StatusUnauthorized, "User Not Authenticated")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	tb.URL, tb.Client = srv.URL, srv.Client()
	return tb
}

// Incident is a copy of the record with this number.
func (tb *Table) Incident(number string) Incident {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	inc := tb.find("number", number)
	if inc == nil {
		return Incident{}
	}
	out := Incident{Fields: map[string]string{}, WorkNotes: append([]string(nil), inc.WorkNotes...)}
	for k, v := range inc.Fields {
		out.Fields[k] = v
	}
	return out
}

// Len is how many incidents there are.
func (tb *Table) Len() int {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return len(tb.incidents)
}

// Set changes one field in the ServiceNow UI, as a human would.
func (tb *Table) Set(number, field, value string) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	set(tb.find("number", number), field, value)
}

// ReadOnly makes API writes to field do nothing, without an error, as a
// field-level access control does.
func (tb *Table) ReadOnly(field string) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.readOnly[field] = true
}

func (tb *Table) find(field, value string) *Incident {
	for _, inc := range tb.incidents {
		if inc.Fields[field] == value {
			return inc
		}
	}
	return nil
}

func set(inc *Incident, field, value string) {
	if field == "work_notes" { // a journal field: each write is an entry
		inc.WorkNotes = append(inc.WorkNotes, value)
		return
	}
	inc.Fields[field] = value
	if field == "state" {
		inc.Fields["active"] = fmt.Sprint(value != "7" && value != "8")
	}
}

func (tb *Table) create(w http.ResponseWriter, r *http.Request) {
	in, ok := body(w, r)
	if !ok {
		return
	}
	tb.mu.Lock()
	defer tb.mu.Unlock()
	n := len(tb.incidents) + 1
	inc := &Incident{Fields: map[string]string{"sys_id": fmt.Sprintf("%032x", n), "number": fmt.Sprintf("INC%07d", 10000+n)}}
	set(inc, "state", "1")
	for k, v := range in {
		set(inc, k, v)
	}
	tb.incidents = append(tb.incidents, inc)
	answer(w, r, http.StatusCreated, inc)
}

func (tb *Table) query(w http.ResponseWriter, r *http.Request) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	field, value, _ := strings.Cut(r.URL.Query().Get("sysparm_query"), "=")
	found := []any{}
	if inc := tb.find(field, value); inc != nil {
		found = append(found, selected(r, inc))
	}
	write(w, http.StatusOK, map[string]any{"result": found})
}

func (tb *Table) update(w http.ResponseWriter, r *http.Request) {
	in, ok := body(w, r)
	if !ok {
		return
	}
	tb.mu.Lock()
	defer tb.mu.Unlock()
	inc := tb.find("sys_id", r.PathValue("id"))
	if inc == nil {
		fail(w, http.StatusNotFound, "No Record found")
		return
	}
	// ServiceNow's own data policy for a resolved or closed incident.
	if s := in["state"]; (s == "6" || s == "7") && (in["close_code"] == "" || in["close_notes"] == "") {
		fail(w, http.StatusForbidden, "Data Policy Exception: The following fields are mandatory: Resolution code, Resolution notes")
		return
	}
	for k, v := range in {
		if !tb.readOnly[k] {
			set(inc, k, v)
		}
	}
	answer(w, r, http.StatusOK, inc)
}

func body(w http.ResponseWriter, r *http.Request) (map[string]string, bool) {
	var in map[string]string
	if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&in) != nil {
		fail(w, http.StatusBadRequest, "Exception while reading request")
		return nil, false
	}
	return in, true
}

// selected is inc with only the fields sysparm_fields asks for.
func selected(r *http.Request, inc *Incident) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Split(r.URL.Query().Get("sysparm_fields"), ",") {
		out[f] = inc.Fields[f]
	}
	return out
}

func answer(w http.ResponseWriter, r *http.Request, status int, inc *Incident) {
	write(w, status, map[string]any{"result": selected(r, inc)})
}

func fail(w http.ResponseWriter, status int, msg string) {
	write(w, status, map[string]any{"error": map[string]string{"message": msg}, "status": "failure"})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
