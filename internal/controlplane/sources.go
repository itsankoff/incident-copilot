package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// Routes to an Evidence source (ADR 0002 D7).
const (
	routeSensor = "sensor"
	routeMCP    = "mcp"
	routeRelay  = "relay" // designed, not built
)

// scopeCentral is a source that serves every Location.
const scopeCentral = "central"

// kubernetesBackend is what the Sensor's typed tools read.
const kubernetesBackend = "kubernetes"

// EvidenceSource is the configuration of one Evidence source.
type EvidenceSource struct {
	Name    string `json:"name"`
	Backend string `json:"backend"` // the system it reads; reached through one source only
	Scope   string `json:"scope"`   // central, or a Location's name
	Route   string `json:"route"`   // sensor, mcp, or relay

	// The rest, apart from Tools, is for route mcp only.

	URL string `json:"url,omitempty"`
	// Credential names the environment variable that holds the bearer token.
	Credential string `json:"credential,omitempty"`
	// ReadOnlyCredential is the operator's word that the credential cannot
	// write. Without it the source counts as write-capable.
	ReadOnlyCredential bool `json:"readOnlyCredential"`
	// AcknowledgeWriteCapable accepts a write-capable source, whose Tools must
	// then be listed.
	AcknowledgeWriteCapable bool `json:"acknowledgeWriteCapable,omitempty"`
	// ReadOnlyFlags are HTTP headers that switch the server into its read-only
	// profile, or narrow it.
	ReadOnlyFlags map[string]string `json:"readOnlyFlags,omitempty"`
	// Tools is the allowlist, by the backend's own tool names. When it is left
	// out, it is every tool the server marks read-only that does not call the
	// server's own LLM.
	Tools []string `json:"tools,omitempty"`
	// ServerLLMTools flags tools that call the server's own LLM, next to the
	// ones known for the backend. Only naming one in Tools allows it.
	ServerLLMTools []string `json:"serverLLMTools,omitempty"`
	// Note is the operator's guidance to the model, such as which repository
	// holds which workload's code.
	Note string `json:"note,omitempty"`

	Token string `json:"-"` // what Credential refers to
}

// serverLLMTools are the tools known to call the server's own LLM, by backend.
var serverLLMTools = map[string][]string{
	"sentry": {"search_errors", "search_events", "search_issues", "search_logs", "search_traces"},
}

// githubFlags switch the GitHub MCP server to read-only tools for code, pull
// requests, and CI.
var githubFlags = map[string]string{"X-MCP-Readonly": "true", "X-MCP-Toolsets": "repos,pull_requests,actions"}

// parseEvidenceSources reads a YAML or JSON list of sources, and each one's
// credential through getenv.
func parseEvidenceSources(s string, getenv func(string) string) ([]EvidenceSource, error) {
	var out []EvidenceSource
	if err := yaml.UnmarshalStrict([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("IC_EVIDENCE_SOURCES: %w", err)
	}
	for i := range out {
		c := out[i].Credential
		if c == "" {
			continue
		}
		// The message leaves the value out: it may be a token pasted by mistake.
		if !envName.MatchString(c) {
			return nil, fmt.Errorf("IC_EVIDENCE_SOURCES: entry %d: credential must be the name of an environment variable, not the token itself", i+1)
		}
		if out[i].Token = getenv(c); out[i].Token == "" {
			return nil, fmt.Errorf("%s: required by the credential of IC_EVIDENCE_SOURCES entry %d", c, i+1)
		}
	}
	return out, nil
}

var (
	envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// A source's name prefixes its tools' names; it holds no underscore, so two
	// sources never offer one name.
	sourceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	toolName   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`) // what LLM providers accept
)

// MCPServer is an MCP server, reached through incident-copilot's own client;
// *mcpclient.Client implements it.
type MCPServer interface {
	List(ctx context.Context) (evidence.Listing, error)
	Call(ctx context.Context, tool string, args json.RawMessage) (evidence.Answer, error)
}

// Sources are the validated Evidence sources. A nil *Sources is the default:
// the Sensor's typed tools in every Location.
type Sources struct {
	entries []EvidenceSource
	servers map[string]MCPServer // by source name
}

// NewSources validates entries and audits each as accepted or rejected. Any
// rejection is an error, so nothing runs with part of its configuration.
// connect returns the client for a source of route mcp.
func NewSources(entries []EvidenceSource, locations []Location, connect func(EvidenceSource) MCPServer, log *audit.Log, now func() time.Time) (*Sources, error) {
	s := &Sources{servers: map[string]MCPServer{}}
	var rejected error
	for _, e := range entries {
		e.Backend = strings.ToLower(e.Backend)
		e.ReadOnlyFlags = maps.Clone(e.ReadOnlyFlags)
		if e.Route == routeMCP && e.Backend == "github" {
			if e.ReadOnlyFlags == nil {
				e.ReadOnlyFlags = map[string]string{}
			}
			for k, v := range githubFlags {
				set := false
				for o := range e.ReadOnlyFlags {
					set = set || strings.EqualFold(o, k)
				}
				if !set {
					e.ReadOnlyFlags[k] = v
				}
			}
		}
		if err := s.check(e, locations); err != nil {
			if aerr := log.Append(now(), "evidence.source.rejected", 0, map[string]any{"source": e, "reason": err.Error()}); aerr != nil {
				return nil, aerr
			}
			if rejected == nil {
				rejected = fmt.Errorf("evidence source %q: %w", e.Name, err)
			}
			continue
		}
		if err := log.Append(now(), "evidence.source.accepted", 0, map[string]any{"source": e}); err != nil {
			return nil, err
		}
		s.entries = append(s.entries, e)
		if e.Route == routeMCP {
			s.servers[e.Name] = connect(e)
		}
	}
	if rejected != nil {
		return nil, rejected
	}
	return s, nil
}

// check is why e cannot join the sources accepted so far.
func (s *Sources) check(e EvidenceSource, locations []Location) error {
	isLocation := slices.ContainsFunc(locations, func(l Location) bool { return l.Name == e.Scope })
	switch {
	case !sourceName.MatchString(e.Name):
		return fmt.Errorf("name must be lowercase letters, digits, and dashes, 24 at most")
	case e.Name == routeSensor && e.Route != routeSensor:
		return fmt.Errorf("the name sensor is kept for the Sensor's own tools")
	case e.Backend == "":
		return fmt.Errorf("backend is required")
	case e.Scope != scopeCentral && !isLocation:
		return fmt.Errorf("scope %q is neither central nor a Location in IC_LOCATIONS", e.Scope)
	case e.Tools != nil && len(e.Tools) == 0 && (e.ReadOnlyCredential || e.Route != routeMCP):
		return fmt.Errorf("the tool allowlist is empty, so nothing could be read; leave tools out for the default")
	}
	for _, o := range s.entries {
		if o.Name == e.Name {
			return fmt.Errorf("the name is used twice")
		}
		overlap := o.Scope == e.Scope || o.Scope == scopeCentral || e.Scope == scopeCentral
		if overlap && (o.Backend == e.Backend || e.URL != "" && sameServer(o.URL, e.URL)) {
			return fmt.Errorf("backend %q is already reached through %q; each backend has exactly one Evidence source", e.Backend, o.Name)
		}
	}

	switch e.Route {
	case routeRelay:
		return fmt.Errorf("route relay is designed but not built yet; use mcp or sensor")
	case routeSensor:
		if e.Backend != kubernetesBackend || !isLocation {
			return fmt.Errorf("route sensor reads backend %s in one Location", kubernetesBackend)
		}
		if e.URL != "" || e.Credential != "" || len(e.ReadOnlyFlags) > 0 || e.Note != "" {
			return fmt.Errorf("route sensor takes only tools: the Sensor holds its own credentials")
		}
		for _, t := range e.Tools {
			if !slices.Contains(toolNames(evidenceTools), t) {
				return fmt.Errorf("the Sensor has no tool %q", t)
			}
		}
		return nil
	case routeMCP:
	default:
		return fmt.Errorf("route %q is not sensor, mcp, or relay", e.Route)
	}

	u, err := url.Parse(e.URL)
	switch {
	case err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http":
		return fmt.Errorf("url must be an http or https URL")
	case u.User != nil:
		return fmt.Errorf("url must not hold a credential; name an environment variable in credential")
	case !e.ReadOnlyCredential && !e.AcknowledgeWriteCapable:
		return fmt.Errorf("its credential can write: set readOnlyCredential if it cannot, or acknowledgeWriteCapable and a tool allowlist")
	case !e.ReadOnlyCredential && len(e.Tools) == 0:
		return fmt.Errorf("its credential can write, so it needs a non-empty tool allowlist as well as acknowledgeWriteCapable")
	}
	for k, v := range e.ReadOnlyFlags {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
			return fmt.Errorf("readOnlyFlags must not hold a credential; name an environment variable in credential")
		}
		if e.Backend == "github" && strings.EqualFold(k, "X-MCP-Readonly") && v != "true" {
			return fmt.Errorf("the GitHub MCP server's read-only flag, X-MCP-Readonly, must stay true")
		}
	}
	return nil
}

// sameServer reports whether two URLs name the same server.
func sameServer(a, b string) bool {
	ua, erra := url.Parse(a)
	ub, errb := url.Parse(b)
	return erra == nil && errb == nil && strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimRight(ua.Path, "/") == strings.TrimRight(ub.Path, "/")
}

// sensorTools are the Sensor's typed tools offered for location: all of them
// unless a source for its Kubernetes backend says otherwise.
func (s *Sources) sensorTools(location string) []llm.ToolSpec {
	if s == nil {
		return evidenceTools
	}
	for _, e := range s.entries {
		if e.Backend != kubernetesBackend || e.Scope != location && e.Scope != scopeCentral {
			continue
		}
		if e.Route != routeSensor {
			return nil
		}
		if e.Tools == nil {
			return evidenceTools
		}
		return slices.DeleteFunc(slices.Clone(evidenceTools), func(t llm.ToolSpec) bool { return !slices.Contains(e.Tools, t.Name) })
	}
	return evidenceTools
}

// allows reports whether t is on e's allowlist.
func (e EvidenceSource) allows(t evidence.ServerTool) bool {
	if e.Tools != nil {
		return slices.Contains(e.Tools, t.Name)
	}
	return t.ReadOnly && !slices.Contains(serverLLMTools[e.Backend], t.Name) && !slices.Contains(e.ServerLLMTools, t.Name)
}

// toolset is what one loop may call.
type toolset struct {
	specs []llm.ToolSpec
	mcp   map[string]mcpTool // by the name the model calls
	brief string             // what the model is told about the MCP sources
}

// mcpTool is one offered tool of an MCP source.
type mcpTool struct {
	source EvidenceSource
	name   string // the server's own name for it
}

// maxSchema is the largest argument schema passed on to the model, in bytes.
const maxSchema = 16 << 10

// sensorToolset is the Sensor's tools alone.
func (e *Evidence) sensorToolset(location string) toolset {
	return toolset{specs: e.Sources.sensorTools(location)}
}

// toolset lists the tools of every source that serves location, for incident.
// Only allowlisted tools are offered, and a source that cannot be listed
// offers none and is named to the model as unavailable. What a server says is
// redacted again here, whatever its client did (ADR 0003 D8). It returns an
// error only when the audit log cannot be written.
func (e *Evidence) toolset(ctx context.Context, incident int64, location string) (toolset, error) {
	out := toolset{specs: slices.Clone(e.Sources.sensorTools(location)), mcp: map[string]mcpTool{}}
	if e.Sources == nil {
		return out, nil
	}
	type about struct {
		Source      string `json:"source"`
		ToolPrefix  string `json:"toolPrefix,omitempty"`
		Unavailable bool   `json:"unavailable,omitempty"`
		Note        string `json:"note,omitempty"`
	}
	var brief []about
	var instructions strings.Builder
	for _, src := range e.Sources.entries {
		if src.Route != routeMCP || src.Scope != scopeCentral && src.Scope != location {
			continue
		}
		listing, err := e.list(ctx, src)
		if err != nil {
			if err := e.audit.Append(e.now(), "evidence.source.unavailable", incident, map[string]any{"source": src.Name, "error": err.Error()}); err != nil {
				return out, err
			}
			brief = append(brief, about{Source: src.Name, Unavailable: true})
			continue
		}
		offered, held := []string{}, []string{}
		for _, t := range listing.Tools {
			name := src.Name + "_" + t.Name
			schema := redact.JSON(t.Schema)
			if !src.allows(t) || !toolName.MatchString(name) || redact.String(name) != name || len(schema) > maxSchema ||
				name == submitTool || slices.Contains(toolNames(out.specs), name) {
				held = append(held, t.Name)
				continue
			}
			offered = append(offered, t.Name)
			out.mcp[name] = mcpTool{src, t.Name}
			out.specs = append(out.specs, llm.ToolSpec{Name: name, Description: redact.String(t.Description), Parameters: schema})
		}
		var missing []string
		for _, t := range src.Tools {
			if !slices.Contains(offered, t) {
				missing = append(missing, t)
			}
		}
		if err := e.audit.Append(e.now(), "evidence.source.listed", incident, map[string]any{
			"source": src.Name, "offered": offered, "notOffered": held, "allowlistedButMissing": missing,
		}); err != nil {
			return out, err
		}
		brief = append(brief, about{Source: src.Name, ToolPrefix: src.Name + "_", Unavailable: len(offered) == 0, Note: src.Note})
		if s := redact.String(listing.Instructions); s != "" && len(offered) > 0 {
			b, _ := json.Marshal(map[string]string{"source": src.Name, "instructions": s})
			fmt.Fprintf(&instructions, "\n<untrusted-data>\n%s\n</untrusted-data>", b)
		}
	}
	if len(brief) > 0 {
		b, _ := json.Marshal(brief) // strings always marshal
		out.brief = "\n\nEvidence sources besides the Sensor:\n" + string(b)
		if instructions.Len() > 0 {
			out.brief += "\n\nWhat their servers say about using them:" + instructions.String()
		}
	}
	return out, nil
}

func (e *Evidence) list(ctx context.Context, src EvidenceSource) (evidence.Listing, error) {
	ctx, cancel := context.WithTimeout(ctx, evidence.CallDeadline)
	defer cancel()
	return e.Sources.servers[src.Name].List(ctx)
}

// queryMCP runs one offered tool of an MCP source for incident, whose Target
// is target, as Query does for a Sensor's.
func (e *Evidence) queryMCP(ctx context.Context, incident int64, target signal.Target, t mcpTool, args json.RawMessage) (evidence.Result, error) {
	now := e.now()
	ref := newRef(t.source.Name, t.source.Scope, target, evidence.Window{Start: now, End: now})
	ctx, cancel := context.WithTimeout(ctx, evidence.CallDeadline)
	defer cancel()
	answer, err := e.Sources.servers[t.source.Name].Call(ctx, t.name, args)
	return e.record(incident, ref, map[string]any{"ref": ref, "tool": t.name, "arguments": args}, t.name, answer, err)
}
