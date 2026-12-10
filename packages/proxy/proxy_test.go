package proxy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/1797127235/bare/packages/capability/capability"
	"github.com/1797127235/bare/packages/ipc"
)

type fakeAdapter struct{ result capability.Result }

func (f *fakeAdapter) Name() string { return "echo" }
func (f *fakeAdapter) Tools(context.Context) ([]capability.Tool, error) {
	return []capability.Tool{{Name: "echo", Description: "repeat"}}, nil
}
func (f *fakeAdapter) Resources(context.Context) ([]capability.Resource, error) { return nil, nil }
func (f *fakeAdapter) Skills(context.Context) ([]capability.Skill, error)       { return nil, nil }
func (f *fakeAdapter) Invoke(context.Context, string, json.RawMessage) (capability.Result, error) {
	return f.result, nil
}
func (f *fakeAdapter) ReadResource(context.Context, string) ([]byte, error) { return nil, nil }
func (f *fakeAdapter) Close() error                                         { return nil }

func startServer(t *testing.T, mw []Middleware, result capability.Result) Options {
	t.Helper()
	dir := t.TempDir()
	reg, err := capability.New(context.Background(), &fakeAdapter{result: result})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		SessionID:   "s1",
		SockPath:    filepath.Join(dir, "invoke.sock"),
		MeterPath:   filepath.Join(dir, "meter"),
		TraceDir:    filepath.Join(dir, "trace"),
		Middlewares: mw,
	}
	s := New(reg, opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(opts.SockPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server socket never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return opts
}

func call(t *testing.T, sock string, req ipc.Request) ipc.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := ipc.Call(ctx, sock, req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestProxyInvokeRoundtrip(t *testing.T) {
	opts := startServer(t, nil, capability.Result{Text: "hi"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo", Args: json.RawMessage(`{"m":"x"}`)})
	if !resp.OK || resp.Text != "hi" || resp.ExitCode != 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestProxyHelpReturnsDocWithoutInvoking(t *testing.T) {
	opts := startServer(t, nil, capability.Result{Text: "should not be called"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo", Help: true})
	if !resp.OK {
		t.Fatalf("help failed: %+v", resp)
	}
	if !contains(resp.Text, "tool: echo:echo") || contains(resp.Text, "should not be called") {
		t.Errorf("help should show docs only:\n%s", resp.Text)
	}
}

func TestProxyUnknownToolExitsNonZero(t *testing.T) {
	opts := startServer(t, nil, capability.Result{})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:nope"})
	if resp.OK || resp.ExitCode == 0 {
		t.Fatalf("unknown tool must fail: %+v", resp)
	}
}

func TestProxyToolErrorPropagatesExitCode(t *testing.T) {
	opts := startServer(t, nil, capability.Result{Text: "boom", IsError: true})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if resp.OK || resp.ExitCode != 1 || resp.Error != "boom" {
		t.Fatalf("tool error should map to exit 1 with message: %+v", resp)
	}
}

func TestProxyMeterCountsCalls(t *testing.T) {
	opts := startServer(t, nil, capability.Result{Text: "hi"})
	call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	call(t, opts.SockPath, ipc.Request{Tool: "echo:nope"})
	data, err := os.ReadFile(opts.MeterPath)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		SessionID string `json:"session_id"`
		Calls     int    `json:"calls"`
		Errors    int    `json:"errors"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m.SessionID != "s1" || m.Calls != 2 || m.Errors != 1 {
		t.Errorf("meter wrong: %+v (%s)", m, data)
	}
}

func TestProxyTraceMiddlewareWritesLatestAndTurn(t *testing.T) {
	traceDir := t.TempDir()
	opts := startServer(t, []Middleware{Trace(traceDir, nil)}, capability.Result{Text: "hi"})
	call(t, opts.SockPath, ipc.Request{Tool: "echo:echo", Args: json.RawMessage(`{"m":1}`)})
	data, err := os.ReadFile(filepath.Join(traceDir, "latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Tool      string `json:"tool"`
		SessionID string `json:"session_id"`
		TurnID    string `json:"turn_id"`
		PID       int    `json:"pid"`
		OK        bool   `json:"ok"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Tool != "echo:echo" || rec.SessionID != "s1" || !rec.OK {
		t.Errorf("trace record wrong: %+v", rec)
	}
	if rec.PID != os.Getpid() {
		t.Errorf("SO_PEERCRED should attribute caller pid %d, got %d", os.Getpid(), rec.PID)
	}
	if _, err := os.Stat(filepath.Join(traceDir, "turns", rec.TurnID+".json")); err != nil {
		t.Errorf("turn trace file missing: %v", err)
	}
}

func TestProxyShutdownRemovesSocket(t *testing.T) {
	dir := t.TempDir()
	reg, _ := capability.New(context.Background(), &fakeAdapter{})
	sock := filepath.Join(dir, "invoke.sock")
	s := New(reg, Options{SessionID: "s1", SockPath: sock})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown should be clean, got %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Error("socket should be removed on shutdown")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
