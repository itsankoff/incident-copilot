package executor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/action"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// trace is a fake Action and audit writer that record the order of the calls.
type trace struct {
	calls               []string
	failOn              string // the call that fails
	declaration         action.Declaration
	incident            int64
	unblock, inProgress chan struct{} // set: Check waits
}

func (f *trace) call(name string) error {
	f.calls = append(f.calls, name)
	if name == f.failOn {
		return errors.New(name + " broke")
	}
	return nil
}

func (f *trace) Append(_ time.Time, typ string, incident int64, _ any) error {
	f.incident = incident
	return f.call(typ)
}
func (f *trace) Declaration() action.Declaration { return f.declaration }
func (f *trace) Prepare(_ context.Context, _ signal.Target, _ json.RawMessage, version string) (Change, error) {
	return f, f.call("prepare " + version)
}
func (f *trace) Preview(context.Context) (action.Preview, error) {
	return action.Preview{TargetVersion: "4", Fields: []action.FieldChange{{Path: "/spec/x", After: json.RawMessage("1")}}}, f.call("preview")
}
func (f *trace) Apply(context.Context) (string, error) { return "5", f.call("apply") }
func (f *trace) Check(ctx context.Context) error {
	if f.unblock != nil {
		close(f.inProgress)
		select {
		case <-f.unblock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.call("check")
}

func newTrace(failOn string) *trace {
	return &trace{failOn: failOn, declaration: action.Declaration{Name: "poke", TargetKinds: []string{"Deployment"}, Check: "poked", CheckTimeoutSeconds: 60}}
}

func (f *trace) steps() *Steps { return NewSteps("ic-target", []Action{f}, f, time.Now) }

const poke = `{"incident":3,"plan":"p-1","action":"poke","targetVersion":"4","args":{},
	"target":{"platform":"kubernetes","location":"ic-target","namespace":"demo","kind":"Deployment","name":"orders"}}`

func pokeStep(t *testing.T) (st Step) {
	t.Helper()
	if err := json.Unmarshal([]byte(poke), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestAStepRunsInOrderAndStopsWhereItFails(t *testing.T) {
	tests := []struct {
		failOn  string
		calls   string
		outcome Outcome
		version string
	}{
		{"", "step.intent,prepare 4,apply,check,step.result", Succeeded, "5"},
		{"step.intent", "step.intent", Rejected, ""},
		{"prepare 4", "step.intent,prepare 4,step.result", Aborted, ""},
		{"apply", "step.intent,prepare 4,apply,step.result", Failed, ""},
		{"check", "step.intent,prepare 4,apply,check,step.result", Failed, "5"},
		// Applied, but the chain does not say so: not a success.
		{"step.result", "step.intent,prepare 4,apply,check,step.result", Failed, "5"},
	}
	for _, tt := range tests {
		t.Run("failing "+tt.failOn, func(t *testing.T) {
			f := newTrace(tt.failOn)
			got := f.steps().Run(context.Background(), pokeStep(t))
			if calls := strings.Join(f.calls, ","); calls != tt.calls {
				t.Errorf("calls = %s, want %s", calls, tt.calls)
			}
			if got.Outcome != tt.outcome || got.TargetVersion != tt.version || !strings.Contains(got.Reason, tt.failOn) || (got.Reason == "") != (tt.failOn == "") {
				t.Errorf("result = %+v", got)
			}
			if f.incident != 3 {
				t.Errorf("audited under Incident %d", f.incident)
			}
		})
	}
}

func TestAnInvalidStepIsRejectedBeforeAnything(t *testing.T) {
	for name, edit := range map[string]func(*Step){
		"unknown Action":    func(s *Step) { s.Action = "delete_everything" },
		"another Location":  func(s *Step) { s.Target.Location = "aks-prod" },
		"unaccepted kind":   func(s *Step) { s.Target.Kind = "StatefulSet" },
		"unknown argument":  func(s *Step) { s.Args = json.RawMessage(`{"force":true}`) },
		"no Incident":       func(s *Step) { s.Incident = 0 },
		"no Plan":           func(s *Step) { s.Plan = "" },
		"no Target version": func(s *Step) { s.TargetVersion = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f, st := newTrace(""), pokeStep(t)
			edit(&st)
			if got := f.steps().Run(context.Background(), st); got.Outcome != Rejected || got.Reason == "" || len(f.calls) != 0 {
				t.Errorf("result = %+v after %v", got, f.calls)
			}
		})
	}
}

func post(h http.Handler, ctx context.Context, path, contentType, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDebugHandler(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name, path, contentType, body string
		status                        int
		want                          string
	}{
		{"step", "/debug/step", "application/json", poke, 200, `{"outcome":"succeeded","targetVersion":"5"}`},
		{"preview", "/debug/preview", "application/json", poke, 200, `{"targetVersion":"4","fields":[{"path":"/spec/x","after":1}]}`},
		{"a web page's simple request", "/debug/step", "text/plain", poke, 415, "application/json"},
		{"unknown field", "/debug/step", "application/json", `{"approved":true}`, 400, "approved"},
		{"refused preview", "/debug/preview", "application/json", `{}`, 422, "offers no Action"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTrace("")
			w := post(f.steps().DebugHandler(ctx), ctx, tt.path, tt.contentType, tt.body)
			if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.want) {
				t.Errorf("%d %s, want %d %s", w.Code, w.Body, tt.status, tt.want)
			}
			if tt.status != 200 && len(f.calls) != 0 {
				t.Errorf("a refused request reached %v", f.calls)
			}
		})
	}
}

// A dropped connection must not leave an applied step unchecked; stopping the
// Executor ends the check, and the result still reaches the chain.
func TestAStepOutlivesItsSenderButNotTheExecutor(t *testing.T) {
	for _, stop := range []bool{false, true} {
		f := newTrace("")
		f.unblock, f.inProgress = make(chan struct{}), make(chan struct{})
		role, stopRole := context.WithCancel(context.Background())
		request, hangUp := context.WithCancel(context.Background())
		done := make(chan string)
		go func() {
			done <- post(f.steps().DebugHandler(role), request, "/debug/step", "application/json", poke).Body.String()
		}()
		<-f.inProgress
		hangUp()
		want := `"outcome":"succeeded"`
		if stop {
			stopRole()
			want = `"outcome":"failed"`
		} else {
			close(f.unblock)
		}
		if got := <-done; !strings.Contains(got, want) || f.calls[len(f.calls)-1] != "step.result" {
			t.Errorf("stopped=%v: %s after %v", stop, got, f.calls)
		}
		stopRole()
	}
}

func TestLoadConfigKeepsTheDebugListenerOffOrOnLoopback(t *testing.T) {
	env := map[string]string{"IC_EXECUTOR_LOCATION": "ic-target", "IC_CONTROL_PLANE_URL": "http://cp", "IC_EXECUTOR_TOKEN": "t"}
	load := func(addr string) (Config, error) {
		env["IC_DEBUG_ADDR"] = addr
		return LoadConfig(func(k string) string { return env[k] })
	}
	if cfg, err := load(""); err != nil || cfg.DebugAddr != "" || cfg.AuditPath != "audit.jsonl" {
		t.Errorf("defaults: %+v, %v", cfg, err)
	}
	if cfg, err := load("127.0.0.1:8081"); err != nil || cfg.DebugAddr != "127.0.0.1:8081" {
		t.Errorf("loopback: %+v, %v", cfg, err)
	}
	for _, addr := range []string{":8081", "0.0.0.0:8081", "10.0.0.4:8081"} {
		if _, err := load(addr); err == nil {
			t.Errorf("%s was accepted", addr)
		}
	}
}
