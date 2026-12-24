// Package servicenow is the ServiceNow ticketing adapter: one record in the
// incident table per Incident, with later Signals, RCAs, and results as work
// notes. A ticket reference is the incident number, and the record's state is
// the Incident's human-facing state. Work notes are only written, never read:
// nobody approves anything through ServiceNow.
package servicenow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// The values of the incident table's state field that end an incident.
const (
	stateResolved = "6"
	stateClosed   = "7"
	stateCanceled = "8"
)

// Incidents writes tickets to one instance through the Table API.
type Incidents struct {
	baseURL        string // e.g. https://acme.service-now.com
	user, password string
	closeCode      string // the resolution code Close sets
	client         *http.Client
}

func New(baseURL, user, password, closeCode string, client *http.Client) *Incidents {
	return &Incidents{baseURL: strings.TrimSuffix(baseURL, "/"), user: user, password: password, closeCode: closeCode, client: client}
}

// Name names the adapter in the Control plane's log.
func (s *Incidents) Name() string { return "servicenow" }

// URL is incident ref's form.
func (s *Incidents) URL(ref string) string {
	return s.baseURL + "/incident.do?sysparm_query=" + url.QueryEscape("number="+ref)
}

// Mention is the incident number, which is how ServiceNow users name one.
func (s *Incidents) Mention(ref string) string { return ref }

// record holds the fields the adapter reads.
type record struct {
	SysID  string `json:"sys_id"`
	Number string `json:"number"`
	State  string `json:"state"`
	Active string `json:"active"`
}

// ended reports whether r's state ends the incident, and how. An instance may
// add its own states: one that makes the incident inactive ends it too.
func (r record) ended() (bool, string) {
	switch r.State {
	case stateResolved:
		return true, "resolved"
	case stateClosed:
		return true, "closed"
	case stateCanceled:
		return true, "cancelled"
	}
	if r.Active == "false" {
		return true, "inactive, state " + r.State
	}
	return false, ""
}

// Create opens an incident and returns its number.
func (s *Incidents) Create(ctx context.Context, title, body string) (string, error) {
	var r record
	if err := s.do(ctx, http.MethodPost, "", nil, map[string]string{"short_description": title, "description": body}, &r); err != nil {
		return "", fmt.Errorf("servicenow: create incident: %w", err)
	}
	if r.Number == "" {
		return "", fmt.Errorf("servicenow: create incident: the answer has no number")
	}
	return r.Number, nil
}

// codeTag is the markup that makes ServiceNow render a journal entry's text as
// HTML. Comments carry text from Alerts, logs, and the LLM, so none may pass.
var codeTag = regexp.MustCompile(`(?i)\[(/?code)\]`)

// Comment adds a work note to incident ref. Work notes, unlike additional
// comments, are not shown or emailed to the incident's caller.
func (s *Incidents) Comment(ctx context.Context, ref, body string) error {
	if _, err := s.update(ctx, ref, map[string]string{"work_notes": codeTag.ReplaceAllString(body, "[ $1 ]")}); err != nil {
		return fmt.Errorf("servicenow: comment on %s: %w", ref, err)
	}
	return nil
}

// State reports whether incident ref is resolved, closed, or cancelled.
func (s *Incidents) State(ctx context.Context, ref string) (closed bool, reason string, err error) {
	r, err := s.find(ctx, ref)
	if err != nil {
		return false, "", fmt.Errorf("servicenow: read %s: %w", ref, err)
	}
	closed, reason = r.ended()
	return closed, reason, nil
}

// Close moves incident ref to Resolved. ServiceNow itself moves a resolved
// incident to Closed, by the instance's own rules.
func (s *Incidents) Close(ctx context.Context, ref string) error {
	r, err := s.update(ctx, ref, map[string]string{
		"state": stateResolved, "close_code": s.closeCode, "close_notes": "Closed by incident-copilot. The work notes say why.",
	})
	if err != nil {
		return fmt.Errorf("servicenow: resolve %s: %w", ref, err)
	}
	// ServiceNow drops a change to a field the account may not write, and
	// still answers 200.
	if ended, _ := r.ended(); !ended {
		return fmt.Errorf("servicenow: resolve %s: still in state %s; may this account write the state field?", ref, r.State)
	}
	return nil
}

// SetTitle changes the short description of incident ref.
func (s *Incidents) SetTitle(ctx context.Context, ref, title string) error {
	if _, err := s.update(ctx, ref, map[string]string{"short_description": title}); err != nil {
		return fmt.Errorf("servicenow: retitle %s: %w", ref, err)
	}
	return nil
}

// find reads the incident with number ref.
func (s *Incidents) find(ctx context.Context, ref string) (record, error) {
	var rs []record
	if err := s.do(ctx, http.MethodGet, "", url.Values{"sysparm_query": {"number=" + ref}, "sysparm_limit": {"2"}}, nil, &rs); err != nil {
		return record{}, err
	}
	if len(rs) != 1 || rs[0].Number != ref {
		return record{}, fmt.Errorf("want one incident with that number that this account may read, got %d", len(rs))
	}
	return rs[0], nil
}

// update writes fields to incident ref. The Table API addresses a record by
// its sys_id, so it looks that up first.
func (s *Incidents) update(ctx context.Context, ref string, fields map[string]string) (record, error) {
	r, err := s.find(ctx, ref)
	if err != nil {
		return record{}, err
	}
	err = s.do(ctx, http.MethodPatch, "/"+url.PathEscape(r.SysID), nil, fields, &r)
	return r, err
}

// do calls the incident table and decodes the answer's result into out. A POST
// must answer 201 Created, anything else 200 OK.
func (s *Incidents) do(ctx context.Context, method, path string, query url.Values, in map[string]string, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in) // a map of strings always marshals
		body = bytes.NewReader(b)
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set("sysparm_fields", "sys_id,number,state,active")
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+"/api/now/table/incident"+path+"?"+query.Encode(), body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.user, s.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	want := http.StatusOK
	if method == http.MethodPost {
		want = http.StatusCreated
	}
	if resp.StatusCode != want {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("status %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	// A hibernating instance or a login page also answers 200, but not in JSON.
	if err := json.NewDecoder(resp.Body).Decode(&struct{ Result any }{out}); err != nil {
		return fmt.Errorf("not a Table API answer: %w", err)
	}
	return nil
}
