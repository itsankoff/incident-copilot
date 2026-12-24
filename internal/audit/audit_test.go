package audit

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 21, 3, 0, 0, 0, time.UTC)

// writeChain appends three entries to a fresh log and returns its lines.
func writeChain(t *testing.T) (path string, lines []string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, typ := range []string{"signal.received", "triage.decision", "ticket.created"} {
		if err := l.Append(t0.Add(time.Duration(i)*time.Second), typ, 7, map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, strings.SplitAfter(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestVerifyIntactChain(t *testing.T) {
	_, lines := writeChain(t)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	if err := Verify(strings.NewReader(strings.Join(lines, ""))); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !strings.Contains(lines[1], `"incident":7`) {
		t.Errorf("entry does not carry the Incident id: %s", lines[1])
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	_, lines := writeChain(t)
	tests := []struct {
		name  string
		lines []string
	}{
		{"modified entry", []string{lines[0], strings.Replace(lines[1], `"n":1`, `"n":9`, 1), lines[2]}},
		{"removed entry", []string{lines[0], lines[2]}},
		{"removed first entry", []string{lines[1], lines[2]}},
		{"reordered entries", []string{lines[0], lines[2], lines[1]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Verify(strings.NewReader(strings.Join(tt.lines, ""))); err == nil {
				t.Error("Verify accepted a tampered chain")
			}
		})
	}
}

func TestReopenContinuesChain(t *testing.T) {
	path, _ := writeChain(t)
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(t0, "auth.rejected", 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(bytes.NewReader(b)); err != nil {
		t.Fatalf("Verify after reopen: %v", err)
	}
}

func TestOpenRefusesBrokenChain(t *testing.T) {
	path, lines := writeChain(t)
	if err := os.WriteFile(path, []byte(lines[0]+lines[2]), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Error("Open appended to a broken chain")
	}
}

// Every write goes through the redactor, whatever the caller passed.
func TestAppendRedactsSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	gh := "ghp_" + strings.Repeat("0123456789", 3) + "abcdef"
	if err := l.Append(t0, "llm.error", 1, map[string]string{"error": "401 for token " + gh}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), gh) || !strings.Contains(string(b), "401 for token [REDACTED]") {
		t.Errorf("entry = %s", b)
	}
	if err := Verify(bytes.NewReader(b)); err != nil {
		t.Errorf("Verify: %v", err)
	}
}

// brokenDisk fails the next Sync, or the next Write halfway through.
type brokenDisk struct {
	*os.File
	failSync, failWrite bool
}

func (d *brokenDisk) Sync() error {
	if d.failSync {
		return errors.New("fsync: input/output error")
	}
	return d.File.Sync()
}

func (d *brokenDisk) Write(b []byte) (int, error) {
	if d.failWrite {
		n, _ := d.File.Write(b[:len(b)/2])
		return n, errors.New("no space left on device")
	}
	return d.File.Write(b)
}

// An Executor's intent write may fail and a later one succeed: what the failed
// one left behind must not break the chain.
func TestAFailedAppendLeavesTheChainIntact(t *testing.T) {
	for name, disk := range map[string]*brokenDisk{"fsync": {failSync: true}, "write": {failWrite: true}} {
		t.Run(name, func(t *testing.T) {
			path, _ := writeChain(t)
			l, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			disk.File = l.f.(*os.File)
			l.f = disk
			if err := l.Append(t0, "step.intent", 7, nil); err == nil {
				t.Fatal("Append reported a failed write as done")
			}
			disk.failSync, disk.failWrite = false, false
			if err := l.Append(t0, "step.intent", 8, nil); err != nil {
				t.Fatal(err)
			}
			_ = l.Close()
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := Verify(bytes.NewReader(b)); err != nil || bytes.Count(b, []byte("\n")) != 4 {
				t.Errorf("Verify: %v, chain:\n%s", err, b)
			}
		})
	}
}
