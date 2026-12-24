package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/llm"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// targetArgs is the schema of a tool that reads one Target; toolTarget reads
// it.
var targetArgs = json.RawMessage(`{"type":"object","description":"Leave everything out to read the Incident's Target.","properties":{` +
	`"namespace":{"type":"string","description":"the namespace of another Target; leave it out for a kind without one"},` +
	`"kind":{"type":"string","description":"the kind of another Target, such as Deployment"},` +
	`"name":{"type":"string","description":"the name of another Target"}}}`)

// evidenceTools is the allowlist of the Sensor's tools: only these are ever
// offered to the model or called for it (ADR 0003 D7).
var evidenceTools = []llm.ToolSpec{
	{Name: "workload_state", Description: "A Target's spec, status, conditions, and owned pods. The Target may be a Deployment, StatefulSet, DaemonSet, Job, or CronJob in a namespace, or a Node.", Parameters: targetArgs},
	{Name: "events", Description: "Kubernetes events over the last hour about a Target and its pods, about a Node, or, with kind Cluster and any name, about everything that has no namespace.", Parameters: targetArgs},
	{Name: "changes", Description: "What changed on a Target: its deploy annotations (change cause, version, commit), the names of the ConfigMaps it references, and, for a Deployment, the same for each revision it still keeps, whatever its age. A rollback gives an old revision a new number and keeps its createdAt.", Parameters: targetArgs},
	{Name: "list_workloads", Description: "The workloads in a namespace, with how many replicas are ready. Use it to find other Targets to read.", Parameters: json.RawMessage(`{"type":"object","properties":{` +
		`"namespace":{"type":"string","description":"the Incident's namespace when left out"}}}`)},
}

// unavailableTool is an allowlisted tool that is not offered. Reason is the
// Control plane's own words, for the model and the ticket; the Sensor's stay
// in the audit log.
type unavailableTool struct {
	Tool   string `json:"tool"`
	Reason string `json:"reason"`
}

// toolset is the Evidence tools one Incident's loops may call.
type toolset struct {
	specs       []llm.ToolSpec
	unavailable []unavailableTool
	// offline is why no Sensor tool could be offered, or "". It caps the RCA's
	// confidence at low (ADR 0002 D7).
	offline string
}

// toolset asks location's Sensor for the health of its tools and offers the
// allowlisted ones that are healthy, for incident (0 outside any Incident). It
// returns an error only when the audit log cannot be written.
func (e *Evidence) toolset(ctx context.Context, incident int64, location string) (toolset, error) {
	cctx, cancel := context.WithTimeout(ctx, evidence.CallDeadline)
	defer cancel()
	statuses, err := e.link.Tools(cctx, location)

	out := toolset{specs: []llm.ToolSpec{}, unavailable: []unavailableTool{}}
	entry := map[string]any{"location": location}
	if err != nil {
		out.offline = fmt.Sprintf("Location %s did not answer its health check", location)
		if errors.Is(err, evidence.ErrOffline) {
			out.offline = fmt.Sprintf("Location %s is offline", location)
		}
		entry["error"] = redact.String(err.Error())
	}
	problems := map[string]string{}
	for _, spec := range evidenceTools {
		i := slices.IndexFunc(statuses, func(s evidence.ToolStatus) bool { return s.Name == spec.Name })
		reason := ""
		switch {
		case err != nil:
			reason = out.offline
		case i < 0:
			reason = "the Sensor does not have it"
		case statuses[i].Problem != "":
			reason = "it failed its health check"
			problems[spec.Name] = redact.String(statuses[i].Problem)
		}
		if reason == "" {
			out.specs = append(out.specs, spec)
		} else {
			out.unavailable = append(out.unavailable, unavailableTool{spec.Name, reason})
		}
	}
	entry["offered"], entry["unavailable"], entry["problems"] = toolNames(out.specs), out.unavailable, problems
	return out, e.audit.Append(e.now(), "evidence.tools", incident, entry)
}

// CheckTools runs location's health checks outside any Incident, audits them,
// and returns the names of the tools that would be offered and of those that
// would not. The Control plane runs it each time a Location comes online,
// which after a start is once its Sensor has dialed in.
func (e *Evidence) CheckTools(ctx context.Context, location string) (offered, unavailable []string, err error) {
	tools, err := e.toolset(ctx, 0, location)
	for _, u := range tools.unavailable {
		unavailable = append(unavailable, u.Tool)
	}
	return toolNames(tools.specs), unavailable, err
}

// brief tells the model which tools it does without, or is "".
func (t toolset) brief() string {
	if len(t.unavailable) == 0 {
		return ""
	}
	b, _ := json.Marshal(t.unavailable) // strings always marshal
	return "\nUnavailable tools:\n" + string(b)
}

// gaps is what the RCA must list as not known because tools were unavailable.
func (t toolset) gaps() []string {
	var out []string
	for _, u := range t.unavailable {
		out = append(out, fmt.Sprintf("`%s` was unavailable: %s", u.Tool, u.Reason))
	}
	return out
}

// refuse audits a tool call that never leaves the Control plane.
func (e *Evidence) refuse(incident int64, tool, reason string) error {
	return e.audit.Append(e.now(), "evidence.refused", incident, map[string]string{"tool": tool, "reason": reason})
}

// targetPart is what the model may write in each part of a Target. The parts
// reach the ticket, so nothing in them can break out of its code span.
var targetPart = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,253}$`)

// toolTarget is the Target a call to tool reads: what arguments name, or the
// Incident's own. Its Location is always the Incident's (ADR 0002 D7), and the
// Sensor decides whether its namespace is in scope. why says what is wrong
// with the arguments, for the model.
func toolTarget(tool, arguments string, incident signal.Target) (t signal.Target, why string) {
	var args struct{ Namespace, Kind, Name string }
	if arguments != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			return t, "arguments do not match the " + tool + " schema: " + err.Error()
		}
	}
	for _, p := range []string{args.Namespace, args.Kind, args.Name} {
		if p != "" && !targetPart.MatchString(p) {
			return t, "namespace, kind, and name take only letters, digits, and . _ : -"
		}
	}
	t = incident
	switch {
	case tool == "list_workloads":
		if args.Namespace != "" {
			t.Namespace = args.Namespace
		}
		t.Kind, t.Name = "Namespace", t.Namespace
	case args.Kind != "" && args.Name != "":
		t.Namespace, t.Kind, t.Name = args.Namespace, args.Kind, args.Name
	case args.Namespace != "" || args.Kind != "" || args.Name != "":
		return t, "to read another Target, give its kind and name, and its namespace if it has one"
	}
	return t, ""
}
