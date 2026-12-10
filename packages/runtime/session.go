package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/1797127235/bare/packages/agent/agent"
	"github.com/1797127235/bare/packages/agent/runner"
	"github.com/1797127235/bare/packages/agent/snapshots"
	"github.com/1797127235/bare/packages/config"
	"github.com/1797127235/bare/packages/proxy"
)

// Events are the runtime callbacks a frontend renders. Every field is
// optional; a nil field is dropped.
type Events struct {
	OnDelta   func(string)
	OnOutput  func(string)
	OnCommand func(string)
	OnStatus  func(string)
	OnRetry   func(err error, delay time.Duration)
}

// Options describes one agent session.
type Options struct {
	SessionID  string
	ModelSpec  string
	APIKey     string
	BaseURL    string
	Cwd        string
	Target     string
	MCPPath    string
	SkillDirs  []string
	Middleware string
	Backend    string
	PolicyPath string
	Config     *config.BareConfig
	Events     Events
	Approval   proxy.ApprovalFunc
	BinPath    string
	Logf       func(format string, args ...any)
}

// Session is a running agent with its mount, transcript, and snapshots.
type Session struct {
	ID          string
	Cwd         string
	ModelSpec   string
	ModelDetail string
	Backend     string

	cfg       *config.BareConfig
	apiKey    string
	baseURL   string
	mount     *Mount
	snaps     *snapshots.Snapshots
	ag        *agent.Agent
	events    Events
	release   func()
	turnMu    sync.Mutex
	meta      SessionMeta
	metaMu    sync.Mutex
	tools     []string
	resources []string
	skills    []string
	profiles  []string
	models    map[string]string
}

// Start opens a session and returns it ready for Turn. The caller must Close.
func Start(ctx context.Context, o Options) (s *Session, err error) {
	cwd := o.Cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	cfg := o.Config
	if cfg == nil {
		cfg = config.LoadBareConfig()
	}
	sid := o.SessionID
	if sid == "" {
		sid = NewSessionID()
	}
	middleware := o.Middleware
	if middleware == "" {
		middleware = joinCSV(cfg.Middleware)
		if middleware == "" {
			middleware = "trace"
		}
	}

	sessDir := SessionDir(sid)
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		return nil, err
	}
	release, err := LockSession(sessDir, sid)
	if err != nil {
		return nil, err
	}
	s = &Session{
		ID: sid, Cwd: cwd, cfg: cfg, apiKey: o.APIKey, baseURL: o.BaseURL,
		events: o.Events, release: release,
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()

	m, err := StartMount(ctx, MountOptions{
		Target: o.Target, MCPPath: o.MCPPath, SkillDirs: o.SkillDirs,
		Middleware: middleware, Session: sid, Backend: o.Backend,
		PolicyPath: o.PolicyPath, Approval: o.Approval, Persist: true,
		Cwd: cwd, BinPath: o.BinPath, Logf: o.Logf,
	})
	if err != nil {
		return nil, err
	}
	s.mount = m
	s.Backend = m.Backend
	s.snaps = snapshots.New(sessDir, cwd, DataDir())

	lm, err := ResolveModel(ctx, o.ModelSpec, o.APIKey, o.BaseURL, cfg)
	if err != nil {
		return nil, err
	}
	s.ModelSpec = o.ModelSpec
	s.ModelDetail = profileModel(cfg, o.ModelSpec)

	agentsMD, _ := os.ReadFile(filepath.Join(cwd, "AGENTS.md"))
	rn := runner.NewLocalRunner(cwd, filepath.Join(sessDir, "outputs"), m.Target, m.Server)
	if cfg.TimeoutSec > 0 {
		rn.DefaultTimeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	if cfg.TruncateBytes > 0 {
		rn.TruncateBytes = cfg.TruncateBytes
	}
	if cfg.TruncateLines > 0 {
		rn.TruncateLines = cfg.TruncateLines
	}
	var guard agent.TranscriptGuard
	if m.Guard != nil {
		guard = m.Guard
	}
	s.ag = agent.New(agent.Config{
		Model: lm, Runner: rn, BareRoot: m.Target, Cwd: cwd,
		TranscriptPath: m.TranscriptPath, LastErrorPath: m.LastErrorPath,
		Meter: m.Server, Guard: guard, SessionID: sid,
		AgentsMD:  string(agentsMD),
		OnDelta:   o.Events.OnDelta,
		OnOutput:  o.Events.OnOutput,
		OnCommand: o.Events.OnCommand,
		OnStatus:  o.Events.OnStatus,
		OnRetry:   o.Events.OnRetry,
	})

	cs := m.Registry.Snapshot()
	s.tools = make([]string, len(cs.Tools))
	for i, t := range cs.Tools {
		s.tools[i] = t.Name
	}
	s.resources = make([]string, len(cs.Resources))
	for i, r := range cs.Resources {
		s.resources[i] = r.Path
	}
	s.skills = make([]string, len(cs.Skills))
	for i, sk := range cs.Skills {
		s.skills[i] = sk.Name
	}
	s.profiles = make([]string, 0, len(cfg.Profiles))
	s.models = map[string]string{}
	for name, p := range cfg.Profiles {
		s.profiles = append(s.profiles, name)
		if p.Model != "" {
			s.models[name] = p.Model
		}
	}
	sort.Strings(s.profiles)

	meta := SessionMeta{ID: sid, Cwd: cwd, Model: o.ModelSpec, ModelDetail: s.ModelDetail,
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if old, err := LoadSessionMeta(sessDir); err == nil {
		meta = old
		meta.ID, meta.Cwd = sid, cwd
		meta.Model, meta.ModelDetail = o.ModelSpec, s.ModelDetail
		meta.UpdatedAt = time.Now()
		if meta.CreatedAt.IsZero() {
			meta.CreatedAt = time.Now()
		}
	}
	s.meta = meta
	_ = saveSessionMeta(sessDir, meta)
	return s, nil
}

// Turn runs one user turn, checkpointing the working directory around it.
func (s *Session) Turn(ctx context.Context, input string) (*agent.TurnResult, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	s.touchMeta(input)
	commit, err := s.snaps.Checkpoint(input)
	if err != nil && s.events.OnStatus != nil {
		s.events.OnStatus("checkpoint failed: " + err.Error())
	}
	res, terr := s.ag.Turn(ctx, input)
	s.snaps.Finish(commit)
	return res, terr
}

// SetModel resolves spec and switches the running agent to it.
func (s *Session) SetModel(ctx context.Context, spec string) error {
	lm, err := ResolveModel(ctx, spec, s.apiKey, s.baseURL, s.cfg)
	if err != nil {
		return err
	}
	s.ag.SetModel(lm)
	s.ModelSpec = spec
	s.ModelDetail = profileModel(s.cfg, spec)

	s.UpdateMeta(func(m *SessionMeta) {
		m.Model = spec
		m.ModelDetail = s.ModelDetail
	})
	return nil
}

// touchMeta records the first user message as the title and bumps the clock.
func (s *Session) touchMeta(input string) {
	s.metaMu.Lock()
	if s.meta.Title == "" {
		s.meta.Title = titleOf(input)
	}
	s.meta.Cwd = s.Cwd
	s.meta.Model = s.ModelSpec
	s.meta.ModelDetail = s.ModelDetail
	s.meta.UpdatedAt = time.Now()
	meta := s.meta
	s.metaMu.Unlock()
	_ = saveSessionMeta(SessionDir(s.ID), meta)
}

// Meta returns a copy of the session's header.
func (s *Session) Meta() SessionMeta {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.meta
}

// UpdateMeta applies fn to the session header and persists it.
func (s *Session) UpdateMeta(fn func(*SessionMeta)) SessionMeta {
	s.metaMu.Lock()
	if fn != nil {
		fn(&s.meta)
	}
	s.meta.UpdatedAt = time.Now()
	meta := s.meta
	s.metaMu.Unlock()
	_ = saveSessionMeta(SessionDir(s.ID), meta)
	return meta
}

// LastTurnChanges lists the files the last completed turn touched.
func (s *Session) LastTurnChanges() (*snapshots.TurnChanges, error) {
	if s.snaps == nil {
		return nil, fmt.Errorf("snapshots are unavailable")
	}
	return s.snaps.LastTurnChanges()
}

// RewindPreview describes what taking the last turn back would do now.
func (s *Session) RewindPreview() (*snapshots.RewindPreview, error) {
	if s.snaps == nil {
		return nil, fmt.Errorf("snapshots are unavailable")
	}
	return s.snaps.RewindPreview()
}

// Rewind reverses the last turn's lines; force restores conflicting files too.
func (s *Session) Rewind(force bool) (*snapshots.RewindResult, error) {
	if s.snaps == nil {
		return nil, fmt.Errorf("snapshots are unavailable")
	}
	return s.snaps.Rewind(force)
}

// PutBack returns the files a forced rewind overwrote.
func (s *Session) PutBack() error {
	if s.snaps == nil {
		return fmt.Errorf("snapshots are unavailable")
	}
	return s.snaps.PutBack()
}

// RecordUsage accumulates one finished turn into the session header.
func (s *Session) RecordUsage(res *agent.TurnResult) {
	if res == nil {
		return
	}
	u := res.Usage
	s.UpdateMeta(func(m *SessionMeta) {
		m.Usage.Add(u.InputTokens, u.OutputTokens, u.ReasoningTokens, u.CacheReadTokens, u.CacheCreationTokens, res.ContextTokens)
	})
}

// Undo takes back the last turn's file edits and renders what happened.
func (s *Session) Undo() string {
	if s.snaps == nil {
		return "undo: snapshots are unavailable\n"
	}
	entry, changes, err := s.snaps.Undo()
	if err != nil {
		return "undo: " + err.Error() + "\n"
	}
	return fmt.Sprintf("undid %q\n%s", entry.Label, snapshots.FormatChanges(changes))
}

// UndoDisabled explains why snapshots are unavailable, or "" when they work.
func (s *Session) UndoDisabled() string {
	if s.snaps == nil {
		return "snapshots are unavailable"
	}
	return s.snaps.Disabled()
}

// Meter returns the live meter JSON.
func (s *Session) Meter() string { return readFile(s.mount.MeterPath) }

// Trace returns the latest tool call JSON.
func (s *Session) Trace() string {
	return readFile(filepath.Join(s.mount.TraceDir, "latest.json"))
}

// Snapshots lists the context transcript snapshots.
func (s *Session) Snapshots() string {
	return listSnapshots(filepath.Join(filepath.Dir(s.mount.TranscriptPath), "snapshots"))
}

// Tools, Resources, Skills, Profiles and ProfileModels describe the session's
// projected capabilities and model configuration.
func (s *Session) Tools() []string     { return append([]string(nil), s.tools...) }
func (s *Session) Resources() []string { return append([]string(nil), s.resources...) }
func (s *Session) Skills() []string    { return append([]string(nil), s.skills...) }
func (s *Session) Profiles() []string  { return append([]string(nil), s.profiles...) }
func (s *Session) ProfileModels() map[string]string {
	out := make(map[string]string, len(s.models))
	for k, v := range s.models {
		out[k] = v
	}
	return out
}

// Close unmounts the session and releases its lock. It is safe to call twice.
func (s *Session) Close() {
	if s == nil {
		return
	}
	if s.mount != nil {
		s.mount.Close()
		s.mount = nil
	}
	if s.release != nil {
		s.release()
		s.release = nil
	}
}

// LockSession takes an advisory lock on the session directory so a second
// process cannot corrupt a running session. It returns the release function.
func LockSession(dir, sid string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "session.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("session %s is already running in another bare process", sid)
	}
	return func() {
		_ = flockUnlock(f)
		f.Close()
	}, nil
}

func joinCSV(v []string) string {
	out := ""
	for i, s := range v {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func profileModel(cfg *config.BareConfig, spec string) string {
	if cfg == nil {
		return ""
	}
	if p, ok := cfg.Profiles[spec]; ok {
		return p.Model
	}
	return ""
}

func listSnapshots(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "error: " + err.Error()
	}
	var b []byte
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		b = append(b, fmt.Sprintf("%s\t%d bytes\n", e.Name(), fi.Size())...)
		n++
	}
	if n == 0 {
		return "(no snapshots yet)"
	}
	return string(b)
}

func readFile(path string) string {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		return "error: " + err.Error()
	}
	return string(data)
}

// TurnChangesView is the frontend-facing shape of one turn's file changes.
type TurnChangesView = snapshots.TurnChanges

// ReloadTranscript makes the current transcript file the in-memory history.
func (s *Session) ReloadTranscript() error {
	return s.ag.ReloadTranscript()
}
