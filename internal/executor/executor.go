// Package executor is the Executor role: it dials out to the Control plane,
// advertises the Actions its Location offers, and runs them one step at a
// time. It is the only role that changes state; it never calls an LLM and has
// no access to ticketing (ADR 0003 D1). The link does not carry steps yet
// (#58), so for now they come only from its debug listener.
package executor

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/itsankoff/incident-copilot/internal/action"
)

// Config is the Executor's configuration.
type Config struct {
	Location        string
	ControlPlaneURL string
	Token           string
	AuditPath       string // hash-chained JSONL, the Executor's own chain
	DebugAddr       string // loopback only, "" for none: see Steps.DebugHandler
}

// LoadConfig builds a Config from environment variables read through getenv.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{Location: getenv("IC_EXECUTOR_LOCATION"), ControlPlaneURL: getenv("IC_CONTROL_PLANE_URL"), Token: getenv("IC_EXECUTOR_TOKEN")}
	for key, v := range map[string]string{"IC_EXECUTOR_LOCATION": cfg.Location, "IC_CONTROL_PLANE_URL": cfg.ControlPlaneURL, "IC_EXECUTOR_TOKEN": cfg.Token} {
		if v == "" {
			return Config{}, fmt.Errorf("%s: required", key)
		}
	}
	if cfg.AuditPath = getenv("IC_AUDIT_PATH"); cfg.AuditPath == "" {
		cfg.AuditPath = "audit.jsonl"
	}
	if cfg.DebugAddr = getenv("IC_DEBUG_ADDR"); cfg.DebugAddr != "" {
		if a, err := netip.ParseAddrPort(cfg.DebugAddr); err != nil || !a.Addr().IsLoopback() {
			return Config{}, fmt.Errorf("IC_DEBUG_ADDR: want a loopback address such as 127.0.0.1:8081, got %q", cfg.DebugAddr)
		}
	}
	return cfg, nil
}

// Link is the Executor's end of its link; *link.Client is the HTTP stand-in.
type Link interface {
	// Poll advertises the catalog and waits for the Control plane.
	Poll(ctx context.Context, catalog []action.Declaration) error
}

// Executor keeps its Location's catalog advertised.
type Executor struct {
	// Retry is the wait after a failed or refused poll.
	Retry time.Duration

	link    Link
	catalog []action.Declaration
	logger  *slog.Logger
}

func New(l Link, catalog []action.Declaration, logger *slog.Logger) *Executor {
	return &Executor{Retry: 5 * time.Second, link: l, catalog: catalog, logger: logger}
}

// Run keeps the link up until ctx ends. Every poll carries the catalog, so a
// restarted Control plane learns it on the next poll.
func (e *Executor) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := e.link.Poll(ctx, e.catalog); err != nil {
			if ctx.Err() == nil {
				e.logger.Warn("link down: " + err.Error())
			}
			select {
			case <-ctx.Done():
			case <-time.After(e.Retry):
			}
		}
	}
}
