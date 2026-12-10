// Command bare is the single-binary Bare capability-layer CLI.
// mount + invoke · FUSE projection · governance proxy.
// Session state persists as files under the data directory; resume with run --session <id>.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/1797127235/bare/packages/config"
	"github.com/1797127235/bare/packages/proxy"
	"github.com/1797127235/bare/packages/runtime"
	"github.com/1797127235/bare/packages/toolcmd"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "mount":
		err = mountCmd(os.Args[2:])
	case "run":
		err = runCmd(os.Args[2:])
	case "__invoke":
		err = toolcmd.Invoke(os.Args[2:])
	case "__search":
		err = toolcmd.Search(os.Args[2:])
	case "version", "--version":
		fmt.Println("bare " + version)
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "bare: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bare:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `bare — capability layer for coding agents, where the filesystem is the interface

usage:
  bare run [-m provider/model] [-p PROMPT] [--base-url URL] [--api-key KEY]
           [--session ID] [--target DIR] [--backend fuse|dirfs|auto]
           [--mcp FILE] [--skills DIR]... [--middleware trace,context_guard]
           [--policy FILE]
      Run the built-in reference host (line REPL, or one-shot with -p).
      Reuse --session ID to resume.
  bare mount --target DIR [same capability flags as run]
      Project capabilities for external agents (headless; ask defaults to deny).
  bare __invoke --sock PATH --tool NAME -- [args...]
      Internal: tool stubs call this to reach the daemon.
  bare __search --manifest PATH [--] QUERY...
      Internal: the projected tools/search stub answers from a local manifest.
  bare version

config: ~/.config/bare/config.yaml + .bare/config.yaml (model, profiles,
        middleware, timeout_sec, truncate_bytes/lines, policy)
`)
}

// --- mount (headless, for external agents) ---

type mountFlags struct {
	target     *string
	mcpPath    *string
	middleware *string
	backend    *string
	session    *string
	policyPath *string
	skillDirs  multiFlag
}

func addMountFlags(fs *flag.FlagSet, middlewareDefault string) mountFlags {
	return mountFlags{
		target:     fs.String("target", "", "mount target directory"),
		mcpPath:    fs.String("mcp", "", "mcp.json path (default: .bare/mcp.json, then ~/.config/bare/mcp.json)"),
		middleware: fs.String("middleware", middlewareDefault, "comma-separated middleware (trace, context_guard)"),
		backend:    fs.String("backend", "auto", "projection backend: fuse | dirfs | auto"),
		session:    fs.String("session", "", "session id (reuse one to resume)"),
		policyPath: fs.String("policy", "", "policy.yaml path (default: .bare/policy.yaml if present)"),
		skillDirs:  nil,
	}
}

func mountCmd(argv []string) error {
	fs := newFlagSet("mount")
	mf := addMountFlags(fs, "")
	fs.Var(&mf.skillDirs, "skills", "skill root directory (repeatable)")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *mf.target == "" {
		return fmt.Errorf("mount: --target is required")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m, err := runtime.StartMount(ctx, runtime.MountOptions{
		Target: *mf.target, MCPPath: *mf.mcpPath, SkillDirs: mf.skillDirs,
		Middleware: *mf.middleware, Session: *mf.session, Backend: *mf.backend,
		PolicyPath: *mf.policyPath, Cwd: cwd,
	})
	if err != nil {
		return err
	}
	defer m.Close()
	<-ctx.Done()
	return nil
}

// --- run (built-in agent) ---

type runOptions struct {
	sid        string
	modelSpec  string
	apiKey     string
	baseURL    string
	prompt     string
	cwd        string
	cfg        *config.BareConfig
	target     string
	mcpPath    string
	skillDirs  []string
	middleware string
	backend    string
	policyPath string
}

func runCmd(argv []string) error {
	fs := newFlagSet("run")
	modelSpec := fs.String("model", "", "provider/model-id or config profile name")
	fs.StringVar(modelSpec, "m", "", "shorthand for --model")
	prompt := fs.String("prompt", "", "one-shot prompt (non-interactive)")
	fs.StringVar(prompt, "p", "", "shorthand for --prompt")
	baseURL := fs.String("base-url", "", "override provider base URL")
	apiKey := fs.String("api-key", "", "provider API key (else provider env var)")
	mf := addMountFlags(fs, "")
	fs.Var(&mf.skillDirs, "skills", "skill root directory (repeatable)")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg := config.LoadBareConfig()
	spec := firstNonEmpty(*modelSpec, os.Getenv("BARE_MODEL"), cfg.Model)
	if spec == "" {
		return fmt.Errorf("run: --model is required (provider/model-id, profile, or BARE_MODEL env)")
	}
	middleware := *mf.middleware
	if middleware == "" {
		middleware = strings.Join(cfg.Middleware, ",")
		if middleware == "" {
			middleware = "trace"
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	return runSession(ctx, runOptions{
		sid: *mf.session, modelSpec: spec, apiKey: *apiKey, baseURL: *baseURL,
		prompt: *prompt, cfg: cfg,
		target: *mf.target, mcpPath: *mf.mcpPath, skillDirs: mf.skillDirs,
		middleware: middleware, backend: *mf.backend, policyPath: firstNonEmpty(*mf.policyPath, cfg.Policy),
	})
}

func runSession(ctx context.Context, o runOptions) error {
	approval := func(ctx context.Context, ar proxy.ApprovalRequest) (bool, error) {
		fmt.Fprintf(os.Stderr, "\n⚠ approval required: %s\n  args: %s\n  attribution: turn=%s cmd=%s pid=%d\n  [y] allow / [n] deny: ",
			ar.Tool, ar.Args, ar.Attr.TurnID, ar.Attr.CmdID, ar.Attr.PID)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		default:
			return false, nil
		}
	}
	events := runtime.Events{
		OnDelta:   func(s string) { fmt.Print(s) },
		OnOutput:  func(s string) { fmt.Fprint(os.Stderr, s) },
		OnCommand: func(c string) { fmt.Fprintf(os.Stderr, "$ %s\n", c) },
		OnStatus:  func(s string) { fmt.Fprintln(os.Stderr, s) },
	}
	s, err := runtime.Start(ctx, runtime.Options{
		SessionID: o.sid, ModelSpec: o.modelSpec, APIKey: o.apiKey, BaseURL: o.baseURL,
		Cwd: o.cwd, Target: o.target, MCPPath: o.mcpPath, SkillDirs: o.skillDirs,
		Middleware: o.middleware, Backend: o.backend, PolicyPath: o.policyPath,
		Config: o.cfg, Events: events, Approval: approval,
	})
	if err != nil {
		return err
	}
	defer s.Close()

	if o.prompt != "" {
		ictx, istop := signal.NotifyContext(ctx, os.Interrupt)
		defer istop()
		res, err := s.Turn(ictx, o.prompt)
		if err != nil {
			return err
		}
		fmt.Println()
		fmt.Fprintf(os.Stderr, "[%d steps, %d in / %d out tokens]\n",
			res.Steps, res.Usage.InputTokens, res.Usage.OutputTokens)
		return nil
	}
	return replLoop(ctx, s)
}

func replLoop(ctx context.Context, s *runtime.Session) error {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	var mu sync.Mutex
	var turnCancel context.CancelFunc
	go func() {
		for range sigCh {
			mu.Lock()
			if turnCancel != nil {
				turnCancel()
			} else {
				fmt.Fprintln(os.Stderr, "\n(idle: /exit or Ctrl-D to quit)")
			}
			mu.Unlock()
		}
	}()

	fmt.Fprintln(os.Stderr, "bare — one bash tool, everything is a file. /help for commands.")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			fmt.Println()
			return nil
		}
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "":
			continue
		case line == "/exit" || line == "/quit":
			return nil
		case line == "/help":
			fmt.Println("/model <provider/model|profile>  switch model\n/meter                          show live stats\n/trace                          show last tool call\n/snapshots                      list context snapshots\n/undo                           take back the last turn's file edits\n/session                        show session id\n/exit                           quit")
		case line == "/meter":
			fmt.Println(strings.TrimRight(s.Meter(), "\n"))
		case line == "/trace":
			fmt.Println(strings.TrimRight(s.Trace(), "\n"))
		case line == "/session":
			fmt.Println(s.ID)
		case line == "/snapshots":
			fmt.Println(s.Snapshots())
		case line == "/undo":
			fmt.Print(s.Undo())
		case strings.HasPrefix(line, "/model "):
			spec := strings.TrimSpace(strings.TrimPrefix(line, "/model "))
			if err := s.SetModel(ctx, spec); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				continue
			}
			fmt.Fprintln(os.Stderr, "model switched")
		default:
			tctx, tc := context.WithCancel(ctx)
			mu.Lock()
			turnCancel = tc
			mu.Unlock()
			res, err := s.Turn(tctx, line)
			mu.Lock()
			turnCancel = nil
			mu.Unlock()
			tc()
			if err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				continue
			}
			fmt.Println()
			fmt.Fprintf(os.Stderr, "[%d steps, %d in / %d out tokens]\n",
				res.Steps, res.Usage.InputTokens, res.Usage.OutputTokens)
		}
	}
}

// --- small helpers ---

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
