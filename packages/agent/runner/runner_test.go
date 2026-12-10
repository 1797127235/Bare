package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestRunner(t *testing.T) *LocalRunner {
	t.Helper()
	dir := t.TempDir()
	return NewLocalRunner(dir, filepath.Join(dir, "spill"), dir, nil)
}

func TestRunnerCapturesOutputAndExitCode(t *testing.T) {
	r := newTestRunner(t)
	res, err := r.Run(context.Background(), Request{Command: "echo hello; echo oops >&2; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != "hello" || strings.TrimSpace(res.Stderr) != "oops" || res.ExitCode != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunnerCwdPersistsAcrossCommands(t *testing.T) {
	r := newTestRunner(t)
	sub := filepath.Join(r.Cwd(), "subdir")
	os.MkdirAll(sub, 0755)
	if _, err := r.Run(context.Background(), Request{Command: "cd subdir"}); err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), Request{Command: "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != sub {
		t.Errorf("cwd should persist: want %q, got %q", sub, res.Stdout)
	}
}

func TestRunnerTimeoutKillsWholeProcessGroup(t *testing.T) {
	r := newTestRunner(t)
	// Spawn a background child that outlives the parent command; the group
	// kill must take it out too.
	marker := filepath.Join(r.Cwd(), "child-alive")
	cmd := "sleep 30 & echo $! > " + marker + "; sleep 30"
	start := time.Now()
	res, err := r.Run(context.Background(), Request{Command: cmd, TimeoutSec: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("expected timeout: %+v", res)
	}
	if time.Since(start) > 8*time.Second {
		t.Error("timeout took too long; group kill likely failed")
	}
	// Give the killed child a moment, then verify it is gone.
	time.Sleep(200 * time.Millisecond)
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	pid := strings.TrimSpace(string(data))
	if _, err := os.Stat("/proc/" + pid); !os.IsNotExist(err) {
		t.Errorf("background child %s survived process-group kill", pid)
	}
}

func TestRunnerUserCancelReports130(t *testing.T) {
	r := newTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	res, err := r.Run(ctx, Request{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 130 {
		t.Errorf("user cancel should report 130, got %d", res.ExitCode)
	}
}

func TestRunnerLargeOutputSpillsToDisk(t *testing.T) {
	r := newTestRunner(t)
	res, err := r.Run(context.Background(), Request{Command: "seq 1 5000"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SpillPath == "" {
		t.Fatal("large output should spill")
	}
	full, err := os.ReadFile(res.SpillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(full), "5000") {
		t.Error("spill file must contain full output")
	}
	if len(res.Stdout) >= len(string(full)) {
		t.Error("model-facing output should be truncated")
	}
	if !strings.Contains(res.Stdout, res.SpillPath) {
		t.Error("truncated output must point at the spill path")
	}
	if !strings.Contains(res.Stdout, "1\n") || !strings.Contains(res.Stdout, "5000") {
		t.Error("truncation should keep head and tail")
	}
}

func TestRunnerNonInteractiveEnv(t *testing.T) {
	r := newTestRunner(t)
	res, err := r.Run(context.Background(), Request{Command: "echo $GIT_TERMINAL_PROMPT $PAGER $CI; read -t 1 x || echo no-stdin"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "0 cat 1") {
		t.Errorf("non-interactive env missing: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "no-stdin") {
		t.Errorf("stdin should be empty/non-interactive: %q", res.Stdout)
	}
}

func TestRunnerRegistersAttribution(t *testing.T) {
	reg := &fakeReg{}
	dir := t.TempDir()
	r := NewLocalRunner(dir, dir, dir, reg)
	r.SetTurn("t1")
	if _, err := r.Run(context.Background(), Request{Command: "true"}); err != nil {
		t.Fatal(err)
	}
	if reg.registered != 1 || reg.unregistered != 1 || reg.lastTurn != "t1" {
		t.Errorf("attribution registration wrong: %+v", reg)
	}
}

type fakeReg struct {
	registered, unregistered int
	lastTurn                 string
}

func (f *fakeReg) RegisterCmd(pgid int, turnID, cmdID string) {
	f.registered++
	f.lastTurn = turnID
}
func (f *fakeReg) UnregisterCmd(pgid int) { f.unregistered++ }

func TestRunnerLineBudgetTruncates(t *testing.T) {
	r := newTestRunner(t)
	res, err := r.Run(context.Background(), Request{Command: "seq 1 300"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SpillPath == "" {
		t.Fatal("line-heavy output should spill")
	}
	if n := strings.Count(res.Stdout, "\n"); n > r.TruncateLines+10 {
		t.Errorf("line budget not applied: %d lines for a %d-line budget", n, r.TruncateLines)
	}
	if !strings.Contains(res.Stdout, "1\n") || !strings.Contains(res.Stdout, "300") {
		t.Error("line truncation should keep head and tail")
	}
	full, err := os.ReadFile(res.SpillPath)
	if err != nil || !strings.Contains(string(full), "300") {
		t.Errorf("spill file must hold the full output: %v", err)
	}
}

func TestRunnerSmallOutputDoesNotSpill(t *testing.T) {
	r := newTestRunner(t)
	res, err := r.Run(context.Background(), Request{Command: "seq 1 50"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SpillPath != "" {
		t.Errorf("small output must not spill, got %s", res.SpillPath)
	}
	if strings.Count(res.Stdout, "\n") != 50 {
		t.Errorf("small output must stay intact: %q", res.Stdout)
	}
}
