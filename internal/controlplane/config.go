package controlplane

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/itsankoff/incident-copilot/internal/signal"
)

// Config is the Control plane's configuration. Packaging and the
// configuration model are still to be decided (PRD placeholders), so for now
// it is one Alertmanager Signal source and one ticketing system.
type Config struct {
	ListenAddr   string
	StatePath    string // SQLite
	AuditPath    string // hash-chained JSONL
	Alertmanager signal.Source
	GitHub       *GitHub
	ServiceNow   *ServiceNow // with GitHub also nil: the local ticketing adapter, for demos
	LLM          *LLM        // nil: Incidents are not investigated
	Locations    []Location
	Policy       Policy // autonomy ceilings per Environment
	DebugAddr    string // loopback only: see Evidence.DebugHandler
}

// Location is one watched place, its Environment, and the static token its
// Sensor presents. A Signal can change neither name nor Environment.
type Location struct {
	Name        string
	Environment string
	Token       string
}

// GitHub is the GitHub Issues ticketing configuration.
type GitHub struct {
	APIURL string
	Repo   string // owner/name
	Token  string
}

// ServiceNow is the ServiceNow ticketing configuration.
type ServiceNow struct {
	URL       string // the instance, e.g. https://acme.service-now.com
	User      string
	Password  string // what IC_SERVICENOW_CREDENTIAL refers to
	CloseCode string // resolution code of an incident incident-copilot closes
}

// LLM is the RCA loop's model and budgets. OpenRouter is the only provider.
type LLM struct {
	Key    string
	Model  string // configured; with openrouter/free each answer names its own model
	Budget Budget
}

// LoadConfig builds a Config from environment variables read through getenv.
func LoadConfig(getenv func(string) string) (Config, error) {
	env := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	var missing error
	need := func(key string) string {
		v := getenv(key)
		if v == "" && missing == nil {
			missing = fmt.Errorf("%s: required", key)
		}
		return v
	}

	cfg := Config{
		ListenAddr: env("IC_LISTEN_ADDR", ":8080"),
		StatePath:  env("IC_STATE_PATH", "incident-copilot.db"),
		AuditPath:  env("IC_AUDIT_PATH", "audit.jsonl"),
		DebugAddr:  env("IC_DEBUG_ADDR", "127.0.0.1:8081"),
		Alertmanager: signal.Source{
			Kind:     "alertmanager",
			Instance: need("IC_ALERTMANAGER_INSTANCE"),
			Tokens:   strings.Split(need("IC_ALERTMANAGER_TOKEN"), ","),
			Location: need("IC_ALERTMANAGER_LOCATION"),
			Mapping:  signal.KubePrometheus,
		},
	}
	if missing != nil {
		return Config{}, missing
	}
	var err error
	if cfg.ServiceNow, err = parseServiceNow(getenv); err != nil {
		return Config{}, err
	}
	if cfg.ServiceNow != nil && (getenv("IC_GITHUB_REPO") != "" || getenv("IC_GITHUB_TOKEN") != "") {
		return Config{}, fmt.Errorf("IC_GITHUB_* and IC_SERVICENOW_*: choose one ticketing system")
	}
	switch repo, token := getenv("IC_GITHUB_REPO"), getenv("IC_GITHUB_TOKEN"); {
	case repo != "" && token != "":
		cfg.GitHub = &GitHub{APIURL: env("IC_GITHUB_API_URL", "https://api.github.com"), Repo: repo, Token: token}
	case repo != "" || token != "":
		return Config{}, fmt.Errorf("IC_GITHUB_REPO and IC_GITHUB_TOKEN: set both, or neither for the local ticketing adapter")
	}
	if key := getenv("OPENROUTER_API_KEY"); key != "" {
		cfg.LLM = &LLM{Key: key, Model: env("IC_LLM_MODEL", "openrouter/free")}
		// Conservative defaults until the eval harness tunes them.
		b := &cfg.LLM.Budget
		if b.Steps, err = positiveInt(env("IC_RCA_MAX_STEPS", "8")); err != nil {
			return Config{}, fmt.Errorf("IC_RCA_MAX_STEPS: %w", err)
		}
		if b.Tokens, err = positiveInt(env("IC_RCA_MAX_TOKENS", "100000")); err != nil {
			return Config{}, fmt.Errorf("IC_RCA_MAX_TOKENS: %w", err)
		}
		if b.Time, err = time.ParseDuration(env("IC_RCA_TIMEOUT", "5m")); err != nil || b.Time <= 0 {
			return Config{}, fmt.Errorf("IC_RCA_TIMEOUT: want a positive duration such as 5m")
		}
	}
	// One token, or two during rotation, comma-separated: a bearer token
	// cannot contain a comma.
	if tokens := cfg.Alertmanager.Tokens; len(tokens) > 2 || slices.Contains(tokens, "") {
		return Config{}, fmt.Errorf("IC_ALERTMANAGER_TOKEN: want one token, or two comma-separated during rotation")
	}
	if cfg.Locations, err = parseLocations(getenv("IC_LOCATIONS")); err != nil {
		return Config{}, err
	}
	cfg.Policy = parsePolicy(getenv("IC_ENVIRONMENT_CEILINGS"))
	return cfg, nil
}

// parseServiceNow is nil when ServiceNow is not configured. Its errors never
// repeat a value that could be the password.
func parseServiceNow(getenv func(string) string) (*ServiceNow, error) {
	base, user, credential := getenv("IC_SERVICENOW_URL"), getenv("IC_SERVICENOW_USER"), getenv("IC_SERVICENOW_CREDENTIAL")
	if base == "" && user == "" && credential == "" {
		return nil, nil
	}
	if base == "" || user == "" || credential == "" {
		return nil, fmt.Errorf("IC_SERVICENOW_URL, IC_SERVICENOW_USER, and IC_SERVICENOW_CREDENTIAL: set all three, or none")
	}
	// The password travels with every request, so only loopback may skip TLS.
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1")) {
		return nil, fmt.Errorf("IC_SERVICENOW_URL: want the instance's https URL, such as https://acme.service-now.com, with no credential in it")
	}
	sn := &ServiceNow{URL: strings.TrimSuffix(base, "/"), User: user, Password: getenv(credential), CloseCode: getenv("IC_SERVICENOW_CLOSE_CODE")}
	if sn.Password == "" {
		return nil, fmt.Errorf("IC_SERVICENOW_CREDENTIAL: want the name of a set environment variable that holds the password, not the password itself")
	}
	if sn.CloseCode == "" {
		sn.CloseCode = "No resolution provided"
	}
	return sn, nil
}

// parsePolicy reads comma-separated environment:level entries. A missing or
// unparseable policy does not stop the Control plane: it fails closed, at a
// ceiling of L1 (ADR 0003 D3).
func parsePolicy(s string) Policy {
	if s == "" {
		return Policy{Problem: "is not configured (IC_ENVIRONMENT_CEILINGS)"}
	}
	bad := func(format string, args ...any) Policy {
		return Policy{Problem: "is unparseable (IC_ENVIRONMENT_CEILINGS): " + fmt.Sprintf(format, args...)}
	}
	ceilings := map[string]Level{}
	for _, entry := range strings.Split(s, ",") {
		env, level, ok := strings.Cut(entry, ":")
		if !ok || env == "" {
			return bad("entry %q: want environment:level", entry)
		}
		if _, dup := ceilings[env]; dup {
			return bad("environment %s: named twice", env)
		}
		l, err := ParseLevel(level)
		if err != nil {
			return bad("environment %s: %v", env, err)
		}
		ceilings[env] = l
	}
	return Policy{Ceilings: ceilings}
}

func positiveInt(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("want a positive integer, got %q", s)
	}
	return n, nil
}

// parseLocations reads comma-separated name:environment:token entries. The
// token comes last, so it may hold a colon.
func parseLocations(s string) ([]Location, error) {
	if s == "" {
		return nil, nil
	}
	var out []Location
	seen := map[string]bool{}
	for _, entry := range strings.Split(s, ",") {
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			// The entry holds a token, so it stays out of the message.
			return nil, fmt.Errorf("IC_LOCATIONS: entry %d: want name:environment:token", len(out)+1)
		}
		if seen[parts[0]] {
			return nil, fmt.Errorf("IC_LOCATIONS: location %s: named twice; a Location belongs to exactly one Environment", parts[0])
		}
		seen[parts[0]] = true
		out = append(out, Location{Name: parts[0], Environment: parts[1], Token: parts[2]})
	}
	return out, nil
}
