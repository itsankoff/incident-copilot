package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/mcpclient"
	"github.com/itsankoff/incident-copilot/internal/store"
)

// fakeGitHub is a real MCP server with made-up tools, on loopback. It records
// the calls that reach it.
type fakeGitHub struct {
	mu      sync.Mutex
	calls   []string
	headers http.Header // of the last request
	url     string
}

func startFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{}
	s := mcp.NewServer(&mcp.Implementation{Name: "fake-github", Version: "1"}, &mcp.ServerOptions{
		Instructions: "Page your queries. Debug with " + fakeGHToken,
	})
	add := func(name, description string, readOnly bool, answer *mcp.CallToolResult) {
		s.AddTool(&mcp.Tool{
			Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly},
			InputSchema: json.RawMessage(`{"type":"object","properties":{"sha":{"type":"string","description":"such as ` + fakeAWSKey + `"}}}`),
		}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, name+string(r.Params.Arguments))
			return answer, nil
		})
	}
	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }
	add("get_commit", "Read a commit. Example token "+fakeGHToken, true, &mcp.CallToolResult{Content: text(`{"sha":"abc1234","patch":"-timeout: 5s\n+timeout: 0s"}`)})
	// As GitHub's server does, the JSON writes & as \u0026.
	link, _ := json.Marshal(map[string]string{"logs_url": presignedURL})
	add("get_job_logs", "Read CI logs.", true, &mcp.CallToolResult{Content: text(string(link))})
	add("actions_get", "Read a CI run.", true, &mcp.CallToolResult{IsError: true, Content: text("GET " + presignedURL + ": 403 for " + fakeGHToken)})
	add("ask_ai", "Ask our model.", true, &mcp.CallToolResult{Content: text("hello")})
	add("delete_file", "Delete a file.", false, &mcp.CallToolResult{Content: text("deleted")})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.headers = r.Header.Clone()
		f.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func githubSource(url string, tools ...string) EvidenceSource {
	return EvidenceSource{Name: "github", Backend: "github", Scope: "central", Route: "mcp", URL: url, ReadOnlyCredential: true, Tools: tools,
		Note: "orders is built from acme/orders"}
}

func dial(s EvidenceSource) MCPServer { return mcpclient.New(s.URL, s.Token, s.ReadOnlyFlags) }

var prodLocation = []Location{{Name: "prod", Environment: "production", Token: "x"}}

func startWithSources(t *testing.T, model llm.Client, connect func(EvidenceSource) MCPServer, entries ...EvidenceSource) *harness {
	t.Helper()
	return startWith(t, t.TempDir(), &fakeTickets{}, prodAndStaging(), nil, func(_ *store.Store, log *audit.Log, tickets Ticketing, logger *slog.Logger, now func() time.Time) *Investigator {
		ev := NewEvidence(prodLocation, &fakeLink{}, log, now)
		var err error
		if ev.Sources, err = NewSources(entries, prodLocation, connect, log, now); err != nil {
			t.Fatal(err)
		}
		return NewInvestigator(model, "openrouter/free", testBudget, ev, Remediation{}, tickets, log, logger, now)
	})
}

func callTool(name, args string) llm.Response {
	r := callTools(name)
	r.Message.ToolCalls[0].Arguments = args
	return r
}

func offeredNames(req llm.Request) []string { return toolNames(req.Tools) }

func TestTheRCACitesACommitReadThroughTheMCPSource(t *testing.T) {
	gh := startFakeGitHub(t)
	var first llm.Request
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			first = req
			return callTool("github_get_commit", `{"sha":"abc1234"}`)
		}
		ref := refsIn(t, req)["github_get_commit"]
		if last := req.Messages[len(req.Messages)-1].Content; !strings.Contains(last, "timeout: 0s") || !strings.Contains(last, "<untrusted-data>") {
			t.Errorf("tool result = %s, want the diff inside the untrusted-data frame", last)
		}
		return submit(RCA{
			Summary: []Claim{{ID: "c1", Statement: "The timeout became 0s.", Kind: Observed, Cites: []string{ref}}},
			IntroducedBy: &IntroducedBy{Type: Commit, Ref: "acme/orders@abc1234", Claims: []Claim{
				{ID: "c2", Statement: "abc1234 sets the timeout to 0s.", Kind: Observed, Cites: []string{ref}}}},
			Confidence: Confidence{Level: "high", Claims: []Claim{{ID: "c3", Statement: "Seen in the diff.", Kind: Inferred, Cites: []string{"c2"}}}},
		})
	}}
	h := startWithSources(t, model, dial, githubSource(gh.url, "get_commit"))
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	body := h.rcaComment("1")

	if want := []string{"workload_state", "events", "github_get_commit", "submit_rca"}; !slices.Equal(offeredNames(first), want) {
		t.Errorf("offered %v, want %v", offeredNames(first), want)
	}
	if !strings.Contains(first.Messages[1].Content, "orders is built from acme/orders") {
		t.Errorf("the brief lacks the operator's note: %s", first.Messages[1].Content)
	}
	for _, want := range []string{"Change: commit `acme/orders@abc1234`", "(github_get_commit)", "github_get_commit with `{\"sha\":\"abc1234\"}`", "**Confidence:** high"} {
		if !strings.Contains(body, want) {
			t.Errorf("RCA lacks %q:\n%s", want, body)
		}
	}
	q := ofType(h.auditLog(), "evidence.query")
	if len(q) != 1 || q[0].Incident != 1 || !strings.Contains(string(q[0].Data), `"source":"github"`) || !strings.Contains(string(q[0].Data), `"arguments":{"sha":"abc1234"}`) || !strings.Contains(string(q[0].Data), `"outcome":"ok"`) {
		t.Errorf("evidence.query = %+v", q)
	}
	for _, typ := range []string{"evidence.source.accepted", "evidence.source.listed"} {
		if len(ofType(h.auditLog(), typ)) != 1 {
			t.Errorf("%s not audited once", typ)
		}
	}
}

func TestAToolOffTheAllowlistIsRefusedBeforeItLeaves(t *testing.T) {
	gh := startFakeGitHub(t)
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTools("github_delete_file", "delete_file", "github_get_commit")
		}
		return submit(RCA{Confidence: Confidence{Level: "low"}})
	}}
	h := startWithSources(t, model, dial, githubSource(gh.url, "get_commit"))
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()
	if !slices.Equal(gh.calls, []string{"get_commit{}"}) {
		t.Errorf("calls that reached the server: %v, want get_commit only", gh.calls)
	}
	refused := ofType(h.auditLog(), "evidence.refused")
	if len(refused) != 2 || !strings.Contains(string(refused[0].Data), "github_delete_file") || refused[0].Incident != 1 {
		t.Errorf("evidence.refused = %+v, want both refused calls", refused)
	}
}

func TestArgumentsThatAreNotAnObjectAreRefusedBeforeTheyLeave(t *testing.T) {
	gh := startFakeGitHub(t)
	model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
		if n == 1 {
			return callTool("github_get_commit", `["abc1234"]`)
		}
		return submit(RCA{Confidence: Confidence{Level: "low"}})
	}}
	h := startWithSources(t, model, dial, githubSource(gh.url, "get_commit"))
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()
	if len(gh.calls) != 0 {
		t.Errorf("calls that reached the server: %v, want none", gh.calls)
	}
	refused := ofType(h.auditLog(), "evidence.refused")
	if len(refused) != 1 || !strings.Contains(string(refused[0].Data), "github_get_commit") || !strings.Contains(string(refused[0].Data), "not a JSON object") {
		t.Errorf("evidence.refused = %+v, want the call refused", refused)
	}
}

func TestTheGitHubServerIsAlwaysAskedForItsReadOnlyProfile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend string
		flags   map[string]string
	}{
		{"no flags", "github", nil},
		{"backend in another case", "GitHub", nil},
		{"flag name in another case", "github", map[string]string{"x-mcp-readonly": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := startFakeGitHub(t)
			model := &scriptedLLM{script: func(int, llm.Request) llm.Response { return submit(RCA{Confidence: Confidence{Level: "low"}}) }}
			src := githubSource(gh.url, "get_commit")
			src.Backend, src.ReadOnlyFlags = tc.backend, tc.flags
			h := startWithSources(t, model, dial, src)
			h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
			h.cp.Wait()
			gh.mu.Lock()
			defer gh.mu.Unlock()
			if got := gh.headers.Values("X-MCP-Readonly"); !slices.Equal(got, []string{"true"}) {
				t.Errorf("X-MCP-Readonly = %q, want true", got)
			}
			if got := gh.headers.Get("X-MCP-Toolsets"); got == "" {
				t.Errorf("X-MCP-Toolsets not sent")
			}
		})
	}
}

// leakyMCP is an MCP client whose own redaction pass is off.
type leakyMCP struct{ err error }

func (l leakyMCP) List(context.Context) (evidence.Listing, error) {
	schema, _ := json.Marshal(map[string]any{"type": "object", "description": presignedURL})
	return evidence.Listing{Instructions: "see " + presignedURL + " with " + fakeGHToken, Tools: []evidence.ServerTool{
		{Name: "get_job_logs", Description: "use " + fakeGHToken, Schema: schema, ReadOnly: true},
		{Name: "actions_get", Description: "at " + presignedURL, Schema: schema, ReadOnly: true},
	}}, l.err
}

func (l leakyMCP) Call(_ context.Context, tool string, _ json.RawMessage) (evidence.Answer, error) {
	if tool == "actions_get" {
		return evidence.Answer{Error: "403 at " + presignedURL + " for " + fakeGHToken}, nil
	}
	b, _ := json.Marshal(map[string]string{"logs_url": presignedURL})
	return evidence.Answer{Data: b}, nil
}

// Each pass is tested alone: once with the real client against a leaky server,
// and once with a client that redacts nothing.
func TestSecretsFromAnMCPServerReachNeitherTheLLMNorTheAuditLog(t *testing.T) {
	gh := startFakeGitHub(t)
	for name, connect := range map[string]func(EvidenceSource) MCPServer{
		"real client":  dial,
		"leaky client": func(EvidenceSource) MCPServer { return leakyMCP{} },
		"listing fails": func(EvidenceSource) MCPServer {
			return leakyMCP{err: errors.New("connect " + presignedURL + " with " + fakeGHToken)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var reqs []llm.Request
			model := &scriptedLLM{script: func(n int, req llm.Request) llm.Response {
				reqs = append(reqs, req)
				if n == 1 {
					return callTools("github_get_job_logs", "github_actions_get")
				}
				return submit(RCA{Confidence: Confidence{Level: "low"}})
			}}
			h := startWithSources(t, model, connect, githubSource(gh.url, "get_job_logs", "actions_get"))
			h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
			body := h.rcaComment("1")
			h.auditLog() // verifies the chain
			chain, err := os.ReadFile(filepath.Join(h.dir, "audit.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			seen, _ := json.Marshal(reqs)
			for _, s := range append(secrets, strings.TrimPrefix(fakeSignatureParam, "X-Amz-Signature=")) {
				for where, text := range map[string]string{"an LLM request": string(seen), "the audit log": string(chain), "the ticket": body, "the log": h.logs.String()} {
					if strings.Contains(text, s) {
						t.Errorf("%s holds %q", where, s)
					}
				}
			}
			if name == "listing fails" {
				if !strings.Contains(reqs[0].Messages[1].Content, `"unavailable":true`) || len(reqs[0].Tools) != 3 {
					t.Errorf("a source that cannot be listed: brief %s, tools %v", reqs[0].Messages[1].Content, offeredNames(reqs[0]))
				}
				if len(ofType(h.auditLog(), "evidence.source.unavailable")) != 1 {
					t.Error("evidence.source.unavailable not audited")
				}
				return
			}
			// What stays shows the text got through, redacted.
			for _, want := range []string{"[REDACTED]", "logs_url", "403"} {
				if !strings.Contains(string(seen), want) {
					t.Errorf("LLM requests lack %q", want)
				}
			}
		})
	}
}

func TestAToolThatCallsTheServersOwnLLMNeedsAnExplicitAllowlist(t *testing.T) {
	gh := startFakeGitHub(t)
	for _, tc := range []struct {
		name  string
		tools []string
		want  []string
	}{
		{"default allowlist", nil, []string{"github_actions_get", "github_get_commit", "github_get_job_logs"}},
		{"named", []string{"ask_ai"}, []string{"github_ask_ai"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			model := &scriptedLLM{script: func(_ int, req llm.Request) llm.Response {
				for _, n := range offeredNames(req) {
					if strings.HasPrefix(n, "github_") {
						got = append(got, n)
					}
				}
				return submit(RCA{Confidence: Confidence{Level: "low"}})
			}}
			src := githubSource(gh.url, tc.tools...)
			src.ServerLLMTools = []string{"ask_ai"}
			h := startWithSources(t, model, dial, src)
			h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
			h.cp.Wait()
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("offered %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewSourcesValidatesAndAudits(t *testing.T) {
	gh := githubSource("https://mcp.example/mcp", "get_commit")
	with := func(change func(*EvidenceSource)) EvidenceSource {
		s := gh
		change(&s)
		return s
	}
	sensor := EvidenceSource{Name: "sensor", Backend: "kubernetes", Scope: "prod", Route: "sensor", Tools: []string{"events"}}
	for _, tc := range []struct {
		name    string
		entries []EvidenceSource
		want    string // in the error; "" when accepted
	}{
		{"read-only", []EvidenceSource{gh}, ""},
		{"read-only with the default allowlist", []EvidenceSource{githubSource("https://mcp.example/mcp")}, ""},
		{"sensor and github", []EvidenceSource{sensor, gh}, ""},
		{"write-capable", []EvidenceSource{with(func(s *EvidenceSource) { s.ReadOnlyCredential = false })}, "can write"},
		{"write-capable, acknowledged, no allowlist", []EvidenceSource{with(func(s *EvidenceSource) {
			s.ReadOnlyCredential, s.AcknowledgeWriteCapable, s.Tools = false, true, nil
		})}, "non-empty tool allowlist"},
		{"write-capable, acknowledged, empty allowlist", []EvidenceSource{with(func(s *EvidenceSource) {
			s.ReadOnlyCredential, s.AcknowledgeWriteCapable, s.Tools = false, true, []string{}
		})}, "non-empty tool allowlist"},
		{"write-capable, acknowledged, with an allowlist", []EvidenceSource{with(func(s *EvidenceSource) {
			s.ReadOnlyCredential, s.AcknowledgeWriteCapable = false, true
		})}, ""},
		{"one backend twice", []EvidenceSource{gh, with(func(s *EvidenceSource) { s.Name, s.URL = "gh2", "https://other.example/mcp" })}, "exactly one Evidence source"},
		{"one backend, central and in a Location", []EvidenceSource{gh, with(func(s *EvidenceSource) { s.Name, s.Scope, s.URL = "gh2", "prod", "https://other.example/mcp" })}, "exactly one Evidence source"},
		{"one server under two backend names", []EvidenceSource{gh, with(func(s *EvidenceSource) { s.Name, s.Backend = "gh2", "code" })}, "exactly one Evidence source"},
		{"relay", []EvidenceSource{with(func(s *EvidenceSource) { s.Route = "relay" })}, "not built"},
		{"unknown route", []EvidenceSource{with(func(s *EvidenceSource) { s.Route = "stdio" })}, "not sensor, mcp, or relay"},
		{"unknown scope", []EvidenceSource{with(func(s *EvidenceSource) { s.Scope = "mars" })}, "neither central nor a Location"},
		{"no URL", []EvidenceSource{with(func(s *EvidenceSource) { s.URL = "" })}, "http or https"},
		{"read-only flag switched off", []EvidenceSource{with(func(s *EvidenceSource) { s.ReadOnlyFlags = map[string]string{"X-MCP-Readonly": "false"} })}, "must stay true"},
		{"read-only flag switched off, backend in another case", []EvidenceSource{with(func(s *EvidenceSource) {
			s.Backend, s.ReadOnlyFlags = "GitHub", map[string]string{"X-MCP-Readonly": "false"}
		})}, "must stay true"},
		{"read-only flag switched off, name in another case", []EvidenceSource{with(func(s *EvidenceSource) { s.ReadOnlyFlags = map[string]string{"x-mcp-readonly": "false"} })}, "must stay true"},
		{"one backend twice, in two cases", []EvidenceSource{gh, with(func(s *EvidenceSource) { s.Name, s.Backend, s.URL = "gh2", "GitHub", "https://other.example/mcp" })}, "exactly one Evidence source"},
		{"sensor backend in another case", []EvidenceSource{{Name: "sensor", Backend: "Kubernetes", Scope: "prod", Route: "sensor", Tools: []string{"events"}}}, ""},
		{"credential in the flags", []EvidenceSource{with(func(s *EvidenceSource) { s.ReadOnlyFlags = map[string]string{"authorization": "x"} })}, "must not hold a credential"},
		{"a tool the Sensor lacks", []EvidenceSource{{Name: "sensor", Backend: "kubernetes", Scope: "prod", Route: "sensor", Tools: []string{"exec"}}}, `no tool "exec"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.jsonl")
			log, err := audit.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = log.Close() }()
			_, err = NewSources(tc.entries, prodLocation, func(EvidenceSource) MCPServer { return leakyMCP{} }, log, time.Now)
			chain, _ := os.ReadFile(path)
			if tc.want == "" {
				if err != nil || strings.Count(string(chain), "evidence.source.accepted") != len(tc.entries) {
					t.Errorf("error %v, audit %s; want every source accepted", err, chain)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Count(string(chain), "evidence.source.rejected") != 1 {
				t.Errorf("error %v, audit %s; want one audited rejection with %q", err, chain, tc.want)
			}
		})
	}
}

func TestASensorSourceNarrowsTheSensorsTools(t *testing.T) {
	var got []string
	model := &scriptedLLM{script: func(_ int, req llm.Request) llm.Response {
		got = offeredNames(req)
		return submit(RCA{Confidence: Confidence{Level: "low"}})
	}}
	h := startWithSources(t, model, dial, EvidenceSource{Name: "sensor", Backend: "kubernetes", Scope: "prod", Route: "sensor", Tools: []string{"events"}})
	h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
	h.cp.Wait()
	if want := []string{"events", "submit_rca"}; !slices.Equal(got, want) {
		t.Errorf("offered %v, want %v", got, want)
	}
}

func TestLoadConfigEvidenceSources(t *testing.T) {
	env := required()
	env["GH_MCP_TOKEN"] = "opaque-value"
	env["IC_EVIDENCE_SOURCES"] = `[{name: github, backend: github, scope: central, route: mcp, url: "https://mcp.example/", credential: GH_MCP_TOKEN, readOnlyCredential: true, tools: [get_commit]}]`
	cfg, err := LoadConfig(envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.EvidenceSources) != 1 || cfg.EvidenceSources[0].Token != "opaque-value" || !slices.Equal(cfg.EvidenceSources[0].Tools, []string{"get_commit"}) {
		t.Errorf("EvidenceSources = %+v", cfg.EvidenceSources)
	}
	if b, _ := json.Marshal(cfg.EvidenceSources); strings.Contains(string(b), "opaque-value") {
		t.Errorf("the token is in the source's JSON, which is audited: %s", b)
	}
	for _, bad := range []string{
		`[{name: github, credential: UNSET_VARIABLE}]`,
		`[{name: github, credential: ghp-pasted-token}]`,
		`[{name: github, unknownField: 1}]`,
		`not a list`,
	} {
		env["IC_EVIDENCE_SOURCES"] = bad
		if _, err := LoadConfig(envMap(env)); err == nil || strings.Contains(err.Error(), "ghp-pasted-token") {
			t.Errorf("%s: error %v, want one without the pasted token", bad, err)
		}
	}
}

func TestGate1ChecksIntroducedBy(t *testing.T) {
	for _, tc := range []struct {
		ib   IntroducedBy
		want string
	}{
		{IntroducedBy{Type: PullRequest, Ref: "acme/orders#7", Claims: []Claim{{ID: "c1", Statement: "Read nowhere.", Kind: Observed, Cites: []string{"made-up"}}}}, "cites made-up, which is not an Evidence query"},
		{IntroducedBy{Type: "branch", Ref: "main"}, `type "branch" is not one of`},
		{IntroducedBy{Type: Commit}, "does not fit its ref"},
	} {
		model := &scriptedLLM{script: func(int, llm.Request) llm.Response {
			return submit(RCA{IntroducedBy: &tc.ib, Confidence: Confidence{Level: "high"}})
		}}
		h := startRCA(t, model, &fakeLink{}, testBudget)
		h.send(tokenProd, alert("KubePodCrashLooping", "aaa", orders))
		if body := h.rcaComment("1"); !strings.Contains(body, tc.want) || !strings.Contains(body, "**Confidence:** low") {
			t.Errorf("RCA lacks %q at low confidence:\n%s", tc.want, body)
		}
	}
}
