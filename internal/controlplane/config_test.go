package controlplane

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/signal"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func required() map[string]string {
	return map[string]string{
		"IC_ALERTMANAGER_INSTANCE": "kind-am",
		"IC_ALERTMANAGER_TOKEN":    "t1",
		"IC_ALERTMANAGER_LOCATION": "ic-target",
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(envMap(required()))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ListenAddr != ":8080" || cfg.StatePath == "" || cfg.AuditPath == "" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	am := cfg.Alertmanager
	if am.Kind != "alertmanager" || am.Instance != "kind-am" || !slices.Equal(am.Tokens, []string{"t1"}) || am.Location != "ic-target" {
		t.Errorf("unexpected Alertmanager source: %+v", am)
	}
	if am.Mapping.Platform != signal.KubePrometheus.Platform || len(am.Mapping.Workloads) != len(signal.KubePrometheus.Workloads) {
		t.Errorf("mapping is not kube-prometheus: %+v", am.Mapping)
	}
}

// Without GitHub settings the Control plane runs with the local ticketing
// adapter; a half-set pair is a mistake, not a choice.
func TestLoadConfigGitHub(t *testing.T) {
	cfg, err := LoadConfig(envMap(required()))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.GitHub != nil {
		t.Errorf("GitHub = %+v, want nil without IC_GITHUB_REPO and IC_GITHUB_TOKEN", cfg.GitHub)
	}

	env := required()
	env["IC_GITHUB_REPO"], env["IC_GITHUB_TOKEN"] = "o/r", "gh"
	cfg, err = LoadConfig(envMap(env))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if want := (GitHub{APIURL: "https://api.github.com", Repo: "o/r", Token: "gh"}); cfg.GitHub == nil || *cfg.GitHub != want {
		t.Errorf("GitHub = %+v, want %+v", cfg.GitHub, want)
	}

	for _, set := range []string{"IC_GITHUB_REPO", "IC_GITHUB_TOKEN"} {
		env := required()
		env[set] = "x"
		if _, err := LoadConfig(envMap(env)); err == nil || !strings.Contains(err.Error(), "IC_GITHUB_REPO and IC_GITHUB_TOKEN") {
			t.Errorf("only %s set: error %v, want one naming both variables", set, err)
		}
	}
}

func TestLoadConfigSettleWindow(t *testing.T) {
	for set, want := range map[string]time.Duration{"": 30 * time.Second, "0": 0, "2m": 2 * time.Minute} {
		env := required()
		env["IC_SETTLE_WINDOW"] = set
		if cfg, err := LoadConfig(envMap(env)); err != nil || cfg.SettleWindow != want {
			t.Errorf("IC_SETTLE_WINDOW=%q: %v (err %v), want %v", set, cfg.SettleWindow, err, want)
		}
	}
	for _, set := range []string{"-1s", "30", "soon"} {
		env := required()
		env["IC_SETTLE_WINDOW"] = set
		if _, err := LoadConfig(envMap(env)); err == nil || !strings.Contains(err.Error(), "IC_SETTLE_WINDOW") {
			t.Errorf("IC_SETTLE_WINDOW=%q: error %v, want one naming it", set, err)
		}
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for key := range required() {
		t.Run("missing "+key, func(t *testing.T) {
			env := required()
			delete(env, key)
			_, err := LoadConfig(envMap(env))
			if err == nil || !strings.Contains(err.Error(), key+": required") {
				t.Fatalf("LoadConfig error = %v, want %s: required", err, key)
			}
		})
	}
}

func TestLoadConfigRotationTokens(t *testing.T) {
	env := required()
	env["IC_ALERTMANAGER_TOKEN"] = "old,next"
	cfg, err := LoadConfig(envMap(env))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !slices.Equal(cfg.Alertmanager.Tokens, []string{"old", "next"}) {
		t.Errorf("tokens %q, want old and next", cfg.Alertmanager.Tokens)
	}

	for _, bad := range []string{"a,b,c", "a,", ",b"} {
		env["IC_ALERTMANAGER_TOKEN"] = bad
		if _, err := LoadConfig(envMap(env)); err == nil || !strings.Contains(err.Error(), "IC_ALERTMANAGER_TOKEN") {
			t.Errorf("IC_ALERTMANAGER_TOKEN=%q: error %v, want one naming the variable", bad, err)
		}
	}
}

func TestLoadConfigLocations(t *testing.T) {
	env := required()
	env["IC_LOCATIONS"] = "ic-target:staging:t:1,aks-prod:production:t2"
	cfg, err := LoadConfig(envMap(env))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := []Location{{"ic-target", "staging", "t:1"}, {"aks-prod", "production", "t2"}}
	if !slices.Equal(cfg.Locations, want) {
		t.Errorf("Locations = %+v, want %+v", cfg.Locations, want)
	}

	for _, bad := range []string{"no-environment", "a::secret-token", ":e:secret-token", "a:e:", "a:e:secret-token,a:f:secret-token"} {
		env["IC_LOCATIONS"] = bad
		_, err := LoadConfig(envMap(env))
		if err == nil {
			t.Errorf("IC_LOCATIONS=%q: want an error", bad)
		} else if strings.Contains(err.Error(), "secret-token") {
			t.Errorf("IC_LOCATIONS=%q: token in error: %v", bad, err)
		}
	}
}

// Without an OpenRouter key the Control plane opens tickets but investigates
// nothing.
func TestLoadConfigLLM(t *testing.T) {
	cfg, err := LoadConfig(envMap(required()))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.LLM != nil {
		t.Errorf("LLM = %+v, want nil without OPENROUTER_API_KEY", cfg.LLM)
	}

	env := required()
	env["OPENROUTER_API_KEY"] = "sk-or"
	cfg, err = LoadConfig(envMap(env))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := LLM{Key: "sk-or", Model: "openrouter/free",
		Budget: Budget{Steps: 8, Tokens: 100_000, Time: 5 * time.Minute}}
	if cfg.LLM == nil || *cfg.LLM != want {
		t.Errorf("LLM = %+v, want %+v", cfg.LLM, want)
	}

	env["IC_LLM_MODEL"], env["IC_RCA_MAX_STEPS"], env["IC_RCA_MAX_TOKENS"], env["IC_RCA_TIMEOUT"] = "vendor/model", "3", "500", "30s"
	cfg, err = LoadConfig(envMap(env))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := *cfg.LLM; got.Model != "vendor/model" || got.Budget != (Budget{3, 500, 30 * time.Second}) {
		t.Errorf("LLM = %+v", got)
	}

	for key, bad := range map[string]string{"IC_RCA_MAX_STEPS": "0", "IC_RCA_MAX_TOKENS": "lots", "IC_RCA_TIMEOUT": "-1s"} {
		env := required()
		env["OPENROUTER_API_KEY"], env[key] = "sk-or", bad
		if _, err := LoadConfig(envMap(env)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%s: error %v, want one naming the variable", key, bad, err)
		}
	}
}

// A missing or unparseable policy is not a startup failure: it means a
// ceiling of L1 everywhere (ADR 0003 D3), and Decide says why.
func TestLoadConfigEnvironmentPolicy(t *testing.T) {
	for _, tc := range []struct {
		value    string
		ceilings map[string]Level
		problem  string
	}{
		{"production:L1,staging:L2", map[string]Level{"production": L1, "staging": L2}, ""},
		{"", nil, "is not configured (IC_ENVIRONMENT_CEILINGS)"},
		{"production:L1,staging", nil, `is unparseable (IC_ENVIRONMENT_CEILINGS): entry "staging": want environment:level`},
		{"production:L9", nil, `is unparseable (IC_ENVIRONMENT_CEILINGS): environment production: level "L9": want L0, L1, L2, or L3`},
		{"production:L1,production:L2", nil, "is unparseable (IC_ENVIRONMENT_CEILINGS): environment production: named twice"},
	} {
		env := required()
		env["IC_ENVIRONMENT_CEILINGS"] = tc.value
		cfg, err := LoadConfig(envMap(env))
		if err != nil {
			t.Fatalf("%q: LoadConfig: %v", tc.value, err)
		}
		if cfg.Policy.Problem != tc.problem || len(cfg.Policy.Ceilings) != len(tc.ceilings) {
			t.Errorf("%q: policy %+v, want ceilings %v, problem %q", tc.value, cfg.Policy, tc.ceilings, tc.problem)
		}
		for e, l := range tc.ceilings {
			if cfg.Policy.Ceilings[e] != l {
				t.Errorf("%q: %s ceiling %s, want %s", tc.value, e, cfg.Policy.Ceilings[e], l)
			}
		}
	}
}
