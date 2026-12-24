package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// Link is how the Control plane reaches Sensors. *link.Hub is the HTTP
// stand-in; the real protocol replaces it behind this interface.
type Link interface {
	// Call carries one Call to location's Sensor and waits for its Answer.
	Call(ctx context.Context, location string, c evidence.Call) (evidence.Answer, error)
	Online(location string) bool
}

// Evidence runs Evidence queries: it routes each to the Sensor of its Target's
// Location, or to an MCP server, and audits it under its Evidence ref.
type Evidence struct {
	// Sources are the configured Evidence sources; nil means the Sensor's
	// typed tools in every Location. Set it before the first query.
	Sources *Sources

	locations []Location
	link      Link
	audit     *audit.Log
	now       func() time.Time
}

func NewEvidence(locations []Location, l Link, log *audit.Log, now func() time.Time) *Evidence {
	return &Evidence{locations: locations, link: l, audit: log, now: now}
}

// errAudit marks a query whose audit entry could not be written: the call
// ran, but nothing may use its answer.
var errAudit = errors.New("audit")

// defaultWindow is what a query reads when it names no window.
const defaultWindow = time.Hour

// Query runs q for incident (0 outside any Incident). It redacts the answer
// and its error text on arrival, whatever the Sensor did (ADR 0003 D8). The
// audit entry holds the ref and a digest of the redacted answer, never the
// answer. A failed query still returns its ref, so the
// failure can be reported against it.
func (e *Evidence) Query(ctx context.Context, incident int64, q evidence.Query) (evidence.Result, error) {
	now := e.now()
	if e.Sources != nil && !slices.Contains(toolNames(e.Sources.sensorTools(q.Target.Location)), q.Tool) {
		if err := e.audit.Append(now, "evidence.refused", incident, map[string]string{"tool": q.Tool, "reason": "not on the Sensor's allowlist"}); err != nil {
			return evidence.Result{}, fmt.Errorf("%w: %w", errAudit, err)
		}
		return evidence.Result{}, errors.New("tool not offered")
	}
	if q.Window.End.IsZero() {
		q.Window.End = now
	}
	if q.Window.Start.IsZero() {
		q.Window.Start = q.Window.End.Add(-defaultWindow)
	}
	ref := newRef(routeSensor, q.Target.Location, q.Target, q.Window)

	ctx, cancel := context.WithTimeout(ctx, evidence.CallDeadline)
	defer cancel()
	answer, err := e.link.Call(ctx, ref.Location, evidence.Call{ID: ref.CallID, Query: q})
	return e.record(incident, ref, map[string]any{"ref": ref, "tool": q.Tool}, q.Tool, answer, err)
}

func newRef(source, location string, target signal.Target, w evidence.Window) evidence.Ref {
	return evidence.Ref{CallID: rand.Text(), Source: source, Location: location, Target: target, Window: w}
}

// record redacts what the call named ref brought back, audits it as entry with
// its outcome, and returns it as the call's result.
func (e *Evidence) record(incident int64, ref evidence.Ref, entry map[string]any, tool string, answer evidence.Answer, err error) (evidence.Result, error) {
	answer.Data, answer.Error = redact.JSON(answer.Data), redact.String(answer.Error)
	switch {
	case err != nil:
		entry["outcome"], entry["error"] = "error", err.Error()
	case answer.Error != "":
		entry["outcome"] = "tool_error"
		err = fmt.Errorf("%s: %s", tool, answer.Error)
	default:
		sum := sha256.Sum256(answer.Data)
		entry["outcome"], entry["bytes"], entry["sha256"] = "ok", len(answer.Data), hex.EncodeToString(sum[:])
	}
	if aerr := e.audit.Append(e.now(), "evidence.query", incident, entry); aerr != nil {
		return evidence.Result{Ref: ref}, fmt.Errorf("%w: %w", errAudit, aerr)
	}
	if err != nil {
		return evidence.Result{Ref: ref}, err
	}
	return evidence.Result{Ref: ref, Data: answer.Data}, nil
}

// environment is the Environment of the configured Location named location,
// or "" when it is not configured.
func (e *Evidence) environment(location string) string {
	for _, l := range e.locations {
		if l.Name == location {
			return l.Environment
		}
	}
	return ""
}

// LocationStatus is a configured Location and whether its Sensor is linked.
type LocationStatus struct {
	Name        string `json:"name"`
	Environment string `json:"environment"`
	Online      bool   `json:"online"`
}

// Locations reports every configured Location, in configuration order.
func (e *Evidence) Locations() []LocationStatus {
	out := make([]LocationStatus, 0, len(e.locations))
	for _, l := range e.locations {
		out = append(out, LocationStatus{l.Name, l.Environment, e.link.Online(l.Name)})
	}
	return out
}

// DebugHandler lets an operator run Evidence queries by hand, outside any
// Incident. It has no authentication, so it stays off the port Signal
// sources and Sensors reach, and IC_DEBUG_ADDR defaults to loopback.
func (e *Evidence) DebugHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /debug/evidence", func(w http.ResponseWriter, r *http.Request) {
		var q evidence.Query
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&q); err != nil {
			http.Error(w, "unparseable body", http.StatusBadRequest)
			return
		}
		res, err := e.Query(r.Context(), 0, q)
		switch {
		case errors.Is(err, evidence.ErrOffline):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			http.Error(w, err.Error(), http.StatusBadGateway)
		default:
			writeJSON(w, res)
		}
	})
	mux.HandleFunc("GET /debug/locations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, e.Locations())
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
