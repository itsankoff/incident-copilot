package executor

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"

	"github.com/itsankoff/incident-copilot/internal/redact"
)

// DebugHandler lets an operator preview and run one step by hand, until the
// Control plane drives Plans (#58). It has no authentication and checks no
// approval, so it is served only when IC_DEBUG_ADDR is set, and only on
// loopback. A step runs until ctx ends, not until its sender hangs up, so a
// dropped connection does not cut its mechanical check short.
func (s *Steps) DebugHandler(ctx context.Context) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /debug/preview", func(w http.ResponseWriter, r *http.Request) {
		if st, ok := readStep(w, r); ok {
			p, err := s.Preview(r.Context(), st)
			if err != nil {
				http.Error(w, redact.String(err.Error()), http.StatusUnprocessableEntity)
				return
			}
			writeJSON(w, p)
		}
	})
	mux.HandleFunc("POST /debug/step", func(w http.ResponseWriter, r *http.Request) {
		if st, ok := readStep(w, r); ok {
			writeJSON(w, s.Run(ctx, st))
		}
	})
	return mux
}

func readStep(w http.ResponseWriter, r *http.Request) (st Step, ok bool) {
	// A web page can post to a port-forward on localhost, but not with this
	// content type unless the server lets it.
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		http.Error(w, "want Content-Type: application/json", http.StatusUnsupportedMediaType)
		return st, false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&st); err != nil {
		http.Error(w, "unparseable step: "+err.Error(), http.StatusBadRequest)
		return st, false
	}
	return st, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
