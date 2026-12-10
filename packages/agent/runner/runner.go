// Package runner implements the ShellRunner seam (design §2 boundary 4).
// LocalRunner executes bash with process-group isolation, cwd persistence,
// non-interactive guards, controllable timeouts and large-output spill.
package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Request is one bash command execution.
type Request struct {
	Command    string
	TimeoutSec int // 0 = default
}

// Result is what the model sees (truncated) plus execution metadata.
type Result struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	TimedOut  bool
	SpillPath string // full output file when truncated
	FinalCwd  string
	Duration  time.Duration
}

// ShellRunner is the pluggable execution backend (v0.2+: bwrap/container).
type ShellRunner interface {
	Run(ctx context.Context, req Request) (Result, error)
}

// Registrar links process groups to (turn, cmd) for proxy attribution.
type Registrar interface {
	RegisterCmd(pgid int, turnID, cmdID string)
	UnregisterCmd(pgid int)
}

// LocalRunner runs commands on the local machine as the invoking user.
type LocalRunner struct {
	cwd            string
	spillDir       string
	bareRoot       string
	reg            Registrar
	turnID         string
	cmdSeq         atomic.Int64
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	TruncateBytes  int
	TruncateLines  int
	// OnOutput, when set, receives stdout/stderr chunks as they arrive
	// (design §5.4 live rendering); the model still sees the full result.
	OnOutput func(string)
}

// NewLocalRunner creates a runner rooted at cwd. spillDir receives full
// outputs of truncated commands; reg may be nil (mount-less usage).
func NewLocalRunner(cwd, spillDir, bareRoot string, reg Registrar) *LocalRunner {
	return &LocalRunner{
		cwd: cwd, spillDir: spillDir, bareRoot: bareRoot, reg: reg,
		DefaultTimeout: 120 * time.Second,
		MaxTimeout:     600 * time.Second,
		TruncateBytes:  16 << 10,
		TruncateLines:  200,
	}
}

// SetTurn sets the turn id used for attribution of subsequent commands.
func (r *LocalRunner) SetTurn(turnID string) { r.turnID = turnID }

// Cwd returns the session's current working directory.
func (r *LocalRunner) Cwd() string { return r.cwd }

const truncMarker = "\n… [output truncated: full text at %s — use rg/sed on it] …\n"

// pwdReadTimeout bounds the fd-3 read after the command finished.
const pwdReadTimeout = 2 * time.Second

// Run executes one command with the five baseline guarantees (design §5.3).
func (r *LocalRunner) Run(ctx context.Context, req Request) (Result, error) {
	timeout := r.DefaultTimeout
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	if timeout > r.MaxTimeout {
		timeout = r.MaxTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmdID := fmt.Sprintf("%s-c%04d", r.turnID, r.cmdSeq.Add(1))
	// fd 3 carries the final pwd so cwd survives across separate bash calls.
	pwdR, pwdW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	script := "{ " + req.Command + "\n} ; __bare_rc=$? ; pwd >&3 ; exit $__bare_rc"
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = r.cwd
	cmd.Stdin = nil // /dev/null equivalent: no interactive hangs
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", "PAGER=cat", "CI=1", "DEBIAN_FRONTEND=noninteractive",
		"BARE_ROOT="+r.bareRoot,
	)
	cmd.ExtraFiles = []*os.File{pwdW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	if r.OnOutput != nil {
		live := callbackWriter{r.OnOutput}
		cmd.Stdout = io.MultiWriter(&stdout, live)
		cmd.Stderr = io.MultiWriter(&stderr, live)
	} else {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		pwdR.Close()
		pwdW.Close()
		return Result{}, err
	}
	pwdW.Close()
	pgid := cmd.Process.Pid // Setpgid: pgid == pid
	if r.reg != nil {
		r.reg.RegisterCmd(pgid, r.turnID, cmdID)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	timedOut := false
	select {
	case <-waitCh:
	case <-runCtx.Done():
		timedOut = true
		// Kill the whole process group: pipes and background children too.
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			<-waitCh
		}
	}
	if r.reg != nil {
		r.reg.UnregisterCmd(pgid)
	}
	dur := time.Since(start)

	// A child that escaped the process group (setsid) can still hold fd 3, so
	// the read must not block forever: fall back to the previous cwd instead.
	pwdCh := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(pwdR)
		pwdCh <- data
	}()
	var pwdData []byte
	select {
	case pwdData = <-pwdCh:
	case <-time.After(pwdReadTimeout):
	}
	pwdR.Close()
	finalCwd := strings.TrimSpace(string(pwdData))
	if finalCwd != "" {
		if fi, err := os.Stat(finalCwd); err == nil && fi.IsDir() {
			r.cwd = finalCwd
		}
	}

	res := Result{
		Stdout: stdout.String(), Stderr: stderr.String(),
		FinalCwd: r.cwd, Duration: dur, TimedOut: timedOut,
	}
	if timedOut {
		res.ExitCode = 124
		if ctx.Err() != nil {
			res.ExitCode = 130 // interrupted by user/session cancel
		}
	} else {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}

	needOut, needErr := r.needsTruncation(res.Stdout), r.needsTruncation(res.Stderr)
	if needOut || needErr {
		spill := filepath.Join(r.spillDir, cmdID+".log")
		full := "$ stdout\n" + res.Stdout + "\n$ stderr\n" + res.Stderr
		if err := os.MkdirAll(r.spillDir, 0755); err == nil && os.WriteFile(spill, []byte(full), 0644) == nil {
			if needOut {
				res.Stdout = r.truncate(res.Stdout, spill)
			}
			if needErr {
				res.Stderr = r.truncate(res.Stderr, spill)
			}
			res.SpillPath = spill
		}
	}
	return res, nil
}

// callbackWriter adapts a chunk callback to io.Writer for live tee-ing.
type callbackWriter struct{ fn func(string) }

func (w callbackWriter) Write(p []byte) (int, error) {
	w.fn(string(p))
	return len(p), nil
}

func (r *LocalRunner) needsTruncation(s string) bool {
	return len(s) > r.TruncateBytes || strings.Count(s, "\n") > r.TruncateLines
}

// truncate keeps head and tail so the model sees both ends of long output,
// applying both the line and the byte budget (design §5.3 item 5).
func (r *LocalRunner) truncate(s, spill string) string {
	if s == "" {
		return s
	}
	marker := fmt.Sprintf(truncMarker, spill)
	marked := false
	if r.TruncateLines > 0 {
		if lines := strings.Split(s, "\n"); len(lines) > r.TruncateLines {
			half := r.TruncateLines / 2
			if half < 1 {
				half = 1
			}
			s = strings.Join(lines[:half], "\n") + marker + strings.Join(lines[len(lines)-half:], "\n")
			marked = true
		}
	}
	const halfBytes = 6 << 10
	if len(s) > halfBytes*2+len(marker) {
		mid := marker
		if marked {
			mid = "\n… [further truncated] …\n"
		}
		s = s[:halfBytes] + mid + s[len(s)-halfBytes:]
	}
	return s
}
