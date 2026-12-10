package proxy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/1797127235/bare/packages/capability/capability"
	"github.com/1797127235/bare/packages/config"
	"github.com/1797127235/bare/packages/ipc"
)

func TestPolicyDenyShortCircuits(t *testing.T) {
	p := &config.Policy{Deny: []string{"echo:echo"}}
	opts := startServer(t, []Middleware{Policy(p)}, capability.Result{Text: "should not run"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if resp.OK || resp.Decision != "deny" || resp.ExitCode == 0 {
		t.Fatalf("deny must short-circuit: %+v", resp)
	}
}

func TestPolicyAskWithApprovalApprove(t *testing.T) {
	p := &config.Policy{Ask: []string{"echo:*"}}
	approve := func(ctx context.Context, ar ApprovalRequest) (bool, error) { return true, nil }
	opts := startServer(t, []Middleware{Policy(p), Approval(approve, nil)}, capability.Result{Text: "hi"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if !resp.OK || resp.Text != "hi" || resp.Decision != "allow" {
		t.Fatalf("approved call should run: %+v", resp)
	}
}

func TestPolicyAskWithApprovalDeny(t *testing.T) {
	p := &config.Policy{Ask: []string{"echo:*"}}
	deny := func(ctx context.Context, ar ApprovalRequest) (bool, error) { return false, nil }
	opts := startServer(t, []Middleware{Policy(p), Approval(deny, nil)}, capability.Result{Text: "hi"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if resp.OK || resp.Decision != "deny" {
		t.Fatalf("denied approval must block: %+v", resp)
	}
}

func TestPolicyAskHeadlessDefaultsDeny(t *testing.T) {
	p := &config.Policy{Ask: []string{"echo:*"}}
	opts := startServer(t, []Middleware{Policy(p), Approval(nil, nil)}, capability.Result{Text: "hi"})
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if resp.OK || resp.Decision != "deny" {
		t.Fatalf("headless ask must default to deny: %+v", resp)
	}
}

func TestPolicyArgumentLevelRule(t *testing.T) {
	p := &config.Policy{Rules: []config.PolicyRule{
		{Tool: "echo:echo", Args: map[string]string{"m": "(?i)drop"}, Decision: "deny"},
	}}
	opts := startServer(t, []Middleware{Policy(p)}, capability.Result{Text: "hi"})
	bad := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo", Args: json.RawMessage(`{"m":"DROP table"}`)})
	if bad.OK || bad.Decision != "deny" {
		t.Fatalf("argument rule should deny: %+v", bad)
	}
	good := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo", Args: json.RawMessage(`{"m":"hello"}`)})
	if !good.OK {
		t.Fatalf("non-matching args should pass: %+v", good)
	}
}

func TestPolicyCircuitBreakerPerCommand(t *testing.T) {
	p := &config.Policy{MaxCallsPerCmd: 2}
	opts := startServer(t, []Middleware{Policy(p)}, capability.Result{Text: "hi"})
	for i := 0; i < 2; i++ {
		if resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"}); !resp.OK {
			t.Fatalf("call %d should pass: %+v", i+1, resp)
		}
	}
	resp := call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	if resp.OK || resp.Decision != "deny" {
		t.Fatalf("third call should trip breaker: %+v", resp)
	}
}

func TestTraceRecordsGovernanceDecision(t *testing.T) {
	traceDir := t.TempDir()
	p := &config.Policy{Deny: []string{"echo:*"}}
	opts := startServer(t, []Middleware{Trace(traceDir, nil), Policy(p)}, capability.Result{})
	call(t, opts.SockPath, ipc.Request{Tool: "echo:echo"})
	data, err := os.ReadFile(filepath.Join(traceDir, "latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Decision string `json:"decision"`
		OK       bool   `json:"ok"`
	}
	json.Unmarshal(data, &rec)
	if rec.Decision != "deny" || rec.OK {
		t.Errorf("trace should record deny: %+v", rec)
	}
}
