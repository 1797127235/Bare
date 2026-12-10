package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/1797127235/bare/packages/agent/contextguard"
	"github.com/1797127235/bare/packages/capability/adapters/mcp"
	"github.com/1797127235/bare/packages/capability/adapters/skill"
	"github.com/1797127235/bare/packages/capability/capability"
	"github.com/1797127235/bare/packages/config"
	"github.com/1797127235/bare/packages/mount/dirfs"
	barefuse "github.com/1797127235/bare/packages/mount/fuse"
	"github.com/1797127235/bare/packages/mount/vfs"
	"github.com/1797127235/bare/packages/proxy"
)

// MountOptions describes the capability projection one session needs.
type MountOptions struct {
	Target     string
	MCPPath    string
	SkillDirs  []string
	Middleware string
	Session    string
	Backend    string
	PolicyPath string
	Approval   proxy.ApprovalFunc
	Persist    bool
	Cwd        string
	BinPath    string
	// Logf receives mount diagnostics. Nil writes to stderr.
	Logf func(format string, args ...any)
}

// Mount is one live capability projection: FUSE or dirfs, the invocation
// proxy, the context guard, and the session directories they use.
type Mount struct {
	SID       string
	Target    string
	Sock      string
	Runtime   string
	SessDir   string
	Persist   bool
	Backend   string
	Created   bool
	MeterPath string
	TraceDir  string
	// TranscriptPath and LastErrorPath are the model-visible context files.
	TranscriptPath string
	LastErrorPath  string

	Registry *capability.Registry
	Adapters []capability.Adapter
	Server   *proxy.Server
	Guard    *contextguard.Guard

	fuseSrv     *barefuse.Server
	proxyCancel context.CancelFunc
	proxyDone   chan error
	logf        func(format string, args ...any)
}

// StartMount projects the session capabilities and starts the invocation
// proxy. The caller must Close it.
func StartMount(ctx context.Context, o MountOptions) (m *Mount, err error) {
	cwd := o.Cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	logf := o.Logf
	if logf == nil {
		logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format, args...) }
	}

	sid := o.Session
	if sid == "" {
		if o.Persist {
			sid = NewSessionID()
		} else {
			sid = fmt.Sprintf("mount-%d", os.Getpid())
		}
	}
	runtimeDir := RuntimeDir(sid)
	sock := filepath.Join(runtimeDir, "invoke.sock")
	bin := o.BinPath
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	backendName, err := ResolveBackend(o.Backend, logf)
	if err != nil {
		return nil, err
	}
	mwNames := SplitCSV(o.Middleware)
	wantGuard := false
	for _, name := range mwNames {
		switch name {
		case "trace":
		case "context_guard":
			wantGuard = true
		default:
			return nil, fmt.Errorf("unknown middleware %q (available: trace, context_guard)", name)
		}
	}

	policyPath := ResolvePath(cwd, o.PolicyPath)
	if policyPath == "" {
		policyPath = FirstExisting(ResolvePath(cwd, ".bare/policy.yaml"))
	}
	var pol *config.Policy
	if policyPath != "" {
		pol, err = config.LoadPolicy(policyPath)
		if err != nil {
			return nil, err
		}
		logf("bare: policy loaded from %s\n", policyPath)
	}
	toolVisible := func(string) bool { return true }
	if pol != nil {
		toolVisible = func(name string) bool { return proxy.Visible(pol, name) }
	}

	m = &Mount{
		SID: sid, Sock: sock, Runtime: runtimeDir, Backend: backendName,
		Persist: o.Persist, logf: logf,
	}
	defer func() {
		if err != nil {
			m.Close()
		}
	}()
	if o.Persist {
		m.SessDir = SessionDir(sid)
		if err := os.MkdirAll(m.SessDir, 0755); err != nil {
			return nil, err
		}
	}
	target := o.Target
	if target == "" {
		if o.Persist {
			target = filepath.Join(m.SessDir, "mnt")
		} else {
			return nil, fmt.Errorf("mount: --target is required")
		}
	}
	m.Target = target

	adapters, err := BuildAdapters(ctx, cwd, o.MCPPath, o.SkillDirs)
	if err != nil {
		return nil, err
	}
	m.Adapters = adapters
	reg, err := capability.New(ctx, adapters...)
	if err != nil {
		return nil, err
	}
	m.Registry = reg

	_, statErr := os.Stat(target)
	m.Created = os.IsNotExist(statErr)

	// context/ is persistent per session and survives restarts; meter and trace
	// are live views of the running process (dirfs writes them under the mount).
	var contextDir string
	if o.Persist {
		contextDir = filepath.Join(m.SessDir, "context")
		if err := initContext(contextDir, sid); err != nil {
			return nil, err
		}
	}
	m.MeterPath = filepath.Join(target, "meter")
	m.TraceDir = filepath.Join(target, "trace")
	if backendName == "fuse" {
		stateDir := filepath.Join(runtimeDir, "state")
		if err := initLiveState(stateDir, sid); err != nil {
			return nil, err
		}
		if !o.Persist {
			contextDir = filepath.Join(stateDir, "context")
			if err := initContext(contextDir, sid); err != nil {
				return nil, err
			}
		}
		if wantGuard {
			m.Guard, err = contextguard.New(contextDir)
			if err != nil {
				return nil, err
			}
		}
		tree, err := vfs.Build(ctx, reg, vfs.Options{BinPath: bin, SockPath: sock, SessionID: sid, ToolVisible: toolVisible})
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(target, 0755); err != nil {
			return nil, err
		}
		m.fuseSrv, err = barefuse.Mount(target, tree, contextDir, stateDir, m.Guard)
		if err != nil {
			return nil, fmt.Errorf("fuse mount failed (try --backend dirfs): %w", err)
		}
		m.MeterPath = filepath.Join(stateDir, "meter")
		m.TraceDir = filepath.Join(stateDir, "trace")
	} else {
		if o.Persist && !m.Created {
			// refresh a previous session's projection; context lives outside
			_ = dirfs.Remove(target)
			m.Created = true
		}
		tree, err := vfs.Build(ctx, reg, vfs.Options{BinPath: bin, SockPath: sock, SessionID: sid, LiveWritable: true, ToolVisible: toolVisible})
		if err != nil {
			return nil, err
		}
		if err := dirfs.Materialize(tree, target); err != nil {
			return nil, err
		}
		// 降级目录后端在工具执行清缓存后，自动把该服务下已投影的资料文件刷新到最新内容。
		reg.SetOnInvalidate(func(adapter string) {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			for _, resPath := range reg.AdapterResources(adapter) {
				rel := filepath.Join("resources", resPath)
				if _, err := os.Stat(filepath.Join(target, rel)); err != nil {
					continue // 未投影（例如被策略隐藏）的资料不刷新
				}
				if data, err := reg.ReadResource(rctx, resPath); err == nil {
					_ = dirfs.RefreshFile(target, rel, data)
				}
			}
		})
		if o.Persist {
			// point the projected context/ at the persistent session context
			if err := dirfs.Remove(filepath.Join(target, "context")); err != nil {
				return nil, err
			}
			if err := os.Symlink(contextDir, filepath.Join(target, "context")); err != nil {
				return nil, err
			}
		} else {
			contextDir = filepath.Join(target, "context")
		}
		if wantGuard {
			m.Guard, err = contextguard.New(contextDir)
			if err != nil {
				return nil, err
			}
		}
	}
	m.TranscriptPath = filepath.Join(contextDir, "transcript.md")
	m.LastErrorPath = filepath.Join(contextDir, "last_error")

	var mws []proxy.Middleware
	for _, name := range mwNames {
		if name == "trace" {
			mws = append(mws, proxy.Trace(m.TraceDir, nil))
		}
	}
	if pol != nil {
		mws = append(mws, proxy.Policy(pol), proxy.Approval(o.Approval, nil))
	}
	m.Server = proxy.New(reg, proxy.Options{
		SessionID: sid, SockPath: sock,
		MeterPath: m.MeterPath, TraceDir: m.TraceDir,
		Middlewares: mws,
	})
	if m.Guard != nil {
		m.Guard.SetMeter(func(st contextguard.Stats) {
			m.Server.AddContextStats(st.Snapshots, st.PrefixBreaks, st.LastWrite)
		})
	}
	snap := reg.Snapshot()
	logf("bare: mounted %d tools, %d resources, %d skills at %s (%s backend)\n",
		len(snap.Tools), len(snap.Resources), len(snap.Skills), target, backendName)
	logf("bare: invoke socket %s (export BARE_ROOT=%s)\n", sock, target)

	pctx, cancel := context.WithCancel(ctx)
	m.proxyCancel = cancel
	m.proxyDone = make(chan error, 1)
	go func() { m.proxyDone <- m.Server.ListenAndServe(pctx) }()
	return m, nil
}

// Close unmounts and releases everything StartMount opened. It is safe to
// call twice.
func (m *Mount) Close() {
	if m == nil {
		return
	}
	if m.proxyCancel != nil {
		m.proxyCancel()
		if m.proxyDone != nil {
			<-m.proxyDone
		}
		m.proxyCancel = nil
		m.proxyDone = nil
	}
	for _, a := range m.Adapters {
		a.Close()
	}
	m.Adapters = nil
	if m.fuseSrv != nil {
		_ = m.fuseSrv.Unmount()
		m.fuseSrv.Wait()
		if m.Created && !m.Persist {
			_ = os.Remove(m.Target)
		}
		m.fuseSrv = nil
	} else if m.Created && !m.Persist {
		_ = dirfs.Remove(m.Target)
	}
	if m.Target != "" {
		m.logf("bare: unmounted %s\n", m.Target)
	}
	_ = os.RemoveAll(m.Runtime)
}

// initContext prepares the persistent session context (keeps existing files,
// so run --session <id> resumes the transcript and snapshots).
func initContext(dir, session string) error {
	if err := os.MkdirAll(filepath.Join(dir, "snapshots"), 0755); err != nil {
		return err
	}
	tp := filepath.Join(dir, "transcript.md")
	if _, err := os.Stat(tp); os.IsNotExist(err) {
		if err := os.WriteFile(tp, []byte(vfs.TranscriptHeader(session)), 0644); err != nil {
			return err
		}
	}
	le := filepath.Join(dir, "last_error")
	if _, err := os.Stat(le); os.IsNotExist(err) {
		if err := os.WriteFile(le, nil, 0444); err != nil {
			return err
		}
	}
	return nil
}

// initLiveState prepares ephemeral meter/trace projection files.
func initLiveState(dir, session string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "context"), 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "trace", "turns"), 0755); err != nil {
		return err
	}
	initial := struct {
		SessionID string `json:"session_id"`
		Calls     int    `json:"calls"`
		Errors    int    `json:"errors"`
	}{SessionID: session}
	data, err := json.MarshalIndent(initial, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "meter"), append(data, '\n'), 0644)
}

// BuildAdapters connects the configured MCP servers and local skill roots.
func BuildAdapters(ctx context.Context, cwd, mcpPath string, skillDirs []string) ([]capability.Adapter, error) {
	var adapters []capability.Adapter
	mcpPath = ResolvePath(cwd, mcpPath)
	if mcpPath == "" {
		mcpPath = FirstExisting(
			filepath.Join(cwd, ".bare", "mcp.json"),
			filepath.Join(HomeDir(), ".config", "bare", "mcp.json"),
		)
	}
	if mcpPath != "" {
		cfg, err := config.LoadMCP(mcpPath)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(cfg.Servers))
		for name := range cfg.Servers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			s := cfg.Servers[name]
			a := mcp.New(mcp.Config{Name: name, Command: s.Command, Args: s.Args, Env: s.Env, URL: s.URL})
			if err := a.Connect(ctx); err != nil {
				return nil, err
			}
			adapters = append(adapters, a)
		}
	}
	if len(skillDirs) == 0 {
		skillDirs = []string{
			filepath.Join(cwd, ".agents", "skills"),
			filepath.Join(cwd, ".bare", "skills"),
			filepath.Join(HomeDir(), ".config", "bare", "skills"),
		}
	} else {
		for i, p := range skillDirs {
			skillDirs[i] = ResolvePath(cwd, p)
		}
	}
	adapters = append(adapters, skill.New(skillDirs))
	return adapters, nil
}

// ResolveBackend picks fuse, dirfs, or auto.
func ResolveBackend(name string, logf func(string, ...any)) (string, error) {
	if logf == nil {
		logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format, args...) }
	}
	switch name {
	case "dirfs":
		return "dirfs", nil
	case "fuse":
		if _, err := os.Stat("/dev/fuse"); err != nil {
			return "", fmt.Errorf("fuse backend needs /dev/fuse (try --backend dirfs)")
		}
		return "fuse", nil
	case "", "auto":
		if _, err := os.Stat("/dev/fuse"); err == nil {
			return "fuse", nil
		}
		logf("bare: /dev/fuse unavailable, falling back to dirfs backend\n")
		return "dirfs", nil
	default:
		return "", fmt.Errorf("unknown backend %q (fuse|dirfs|auto)", name)
	}
}
