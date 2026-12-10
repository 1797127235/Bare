package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/1797127235/bare/packages/agent/contextguard"
	"github.com/1797127235/bare/packages/agent/runner"
)

// fakeModel serves a scripted two-step conversation: bash tool call, then text.
func fakeModel(t *testing.T, bodies *[]string) *httptest.Server {
	t.Helper()
	var calls atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(body))
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo bare-agent-works > marker.txt\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"c2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
}

type fakeMeter struct{ in, out int64 }

func (f *fakeMeter) AddTokens(in, out, reasoning, cacheRead, cacheCreation int64) {
	f.in += in
	f.out += out
}

func TestAgentTurnRunsBashLoopAndUpdatesState(t *testing.T) {
	var bodies []string
	srv := fakeModel(t, &bodies)
	defer srv.Close()
	p, err := openai.New(openai.WithAPIKey("test"), openai.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	lm, err := p.LanguageModel(context.Background(), "fake")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.md")
	lastErr := filepath.Join(dir, "last_error")
	os.WriteFile(transcript, []byte("<!-- bare:context v1 session=test -->\n"), 0644)
	os.WriteFile(lastErr, []byte("empty truncation rejected"), 0444)

	meter := &fakeMeter{}
	a := New(Config{
		Model: lm, Runner: runner.NewLocalRunner(dir, dir, dir, nil),
		BareRoot: dir, Cwd: dir,
		TranscriptPath: transcript, LastErrorPath: lastErr,
		Meter: meter, MaxSteps: 10,
	})
	res, err := a.Turn(context.Background(), "create the marker")
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "done" || res.Steps != 2 {
		t.Fatalf("unexpected turn result: %+v", res)
	}
	// bash tool actually executed
	data, err := os.ReadFile(filepath.Join(dir, "marker.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "bare-agent-works" {
		t.Fatalf("bash tool did not run: %q %v", data, err)
	}
	// second model request carries the tool result
	if len(bodies) != 2 || !strings.Contains(bodies[1], "exit_code: 0") {
		t.Errorf("tool result should reach the model, bodies: %d", len(bodies))
	}
	// last_error injected into first request, then cleared
	if !strings.Contains(bodies[0], "empty truncation rejected") {
		t.Error("last_error note should be injected into the turn")
	}
	if data, _ := os.ReadFile(lastErr); len(data) != 0 {
		t.Error("last_error should be cleared after injection")
	}
	// transcript appended with markers
	td, _ := os.ReadFile(transcript)
	if !strings.Contains(string(td), `role=user`) || !strings.Contains(string(td), "done") {
		t.Errorf("transcript not appended: %s", td)
	}
	// meter accumulated both steps
	if meter.in != 30 || meter.out != 8 {
		t.Errorf("meter tokens wrong: %+v", meter)
	}
}

func TestAgentTurnRestoresCorruptedTranscriptAtBoundary(t *testing.T) {
	var bodies []string
	srv := fakeModel(t, &bodies)
	defer srv.Close()
	p, err := openai.New(openai.WithAPIKey("test"), openai.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	lm, err := p.LanguageModel(context.Background(), "fake")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.md")
	lastErr := filepath.Join(dir, "last_error")
	valid := "<!-- bare:context v1 session=test -->\n<!-- bare:turn id=0 role=system -->\ninit\n"
	os.WriteFile(transcript, []byte(valid), 0644)
	guard, err := contextguard.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	// dirfs degradation: the model corrupted the file directly (no interception).
	os.WriteFile(transcript, []byte("corrupted garbage"), 0644)

	a := New(Config{
		Model: lm, Runner: runner.NewLocalRunner(dir, dir, dir, nil),
		BareRoot: dir, Cwd: dir,
		TranscriptPath: transcript, LastErrorPath: lastErr, Guard: guard,
	})
	if _, err := a.Turn(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(transcript)
	if !strings.HasPrefix(string(data), "<!-- bare:context v1") {
		t.Errorf("boundary should restore the snapshot, got: %q", data)
	}
	if len(bodies) == 0 || !strings.Contains(bodies[0], "restored last snapshot") {
		t.Error("restore note should be injected into the turn")
	}
}

func newAgentForTest(t *testing.T, bodies *[]string, dir string, cfg Config) *Agent {
	t.Helper()
	srv := fakeModel(t, bodies)
	t.Cleanup(srv.Close)
	p, err := openai.New(openai.WithAPIKey("test"), openai.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	lm, err := p.LanguageModel(context.Background(), "fake")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model = lm
	cfg.Runner = runner.NewLocalRunner(dir, dir, dir, nil)
	cfg.BareRoot = dir
	cfg.Cwd = dir
	return New(cfg)
}

// Regression: the agent's own appends used to break the guard's own rules, so
// every later turn rolled the transcript back and told the model its write was
// rejected even though it never wrote anything.
func TestAgentAppendsStayValidUnderContextGuard(t *testing.T) {
	var bodies []string
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.md")
	lastErr := filepath.Join(dir, "last_error")
	os.WriteFile(transcript, []byte("<!-- bare:context v1 session=test -->\n<!-- bare:turn id=0 role=system -->\ninit\n"), 0644)
	os.WriteFile(lastErr, nil, 0444)
	guard, err := contextguard.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newAgentForTest(t, &bodies, dir, Config{
		TranscriptPath: transcript, LastErrorPath: lastErr, Guard: guard,
	})
	for _, input := range []string{"first", "second"} {
		if _, err := a.Turn(context.Background(), input); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(transcript)
		if err := contextguard.Validate(data); err != nil {
			t.Fatalf("transcript must stay valid after turn %q: %v\n%s", input, err, data)
		}
	}
	for i, b := range bodies {
		if strings.Contains(b, "restored last snapshot") {
			t.Fatalf("request %d got a rollback note: the agent's own appends were treated as corruption", i)
		}
	}
	data, _ := os.ReadFile(transcript)
	if !strings.Contains(string(data), "second") {
		t.Errorf("both turns must survive in the transcript: %s", data)
	}
}

// A failed model request must not leave its user message behind: the next
// turn would otherwise send two user messages in a row.
func TestAgentFailedTurnLeavesNoDanglingUserMessage(t *testing.T) {
	var bodies []string
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"message":"boom"}}`)
	}))
	defer srv.Close()
	p, err := openai.New(openai.WithAPIKey("test"), openai.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	lm, err := p.LanguageModel(context.Background(), "fake")
	if err != nil {
		t.Fatal(err)
	}
	a := New(Config{
		Model: lm, Runner: runner.NewLocalRunner(dir, dir, dir, nil),
		BareRoot: dir, Cwd: dir, MaxRetries: -1,
	})
	if _, err := a.Turn(context.Background(), "first"); err == nil {
		t.Fatal("expected the failing request to surface an error")
	}
	if n := len(a.History()); n != 0 {
		t.Fatalf("failed turn must leave no messages, got %d: %+v", n, a.History())
	}
}

// FreeHand's repair_tool_pairs: a tool call that never got a result gets an
// error result, so the next request is valid.
func TestAgentRepairsDanglingToolCalls(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{Runner: runner.NewLocalRunner(dir, dir, dir, nil), BareRoot: dir, Cwd: dir})
	a.SetHistory([]fantasy.Message{{
		Role:    fantasy.MessageRoleAssistant,
		Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "call_1", ToolName: "bash", Input: `{"command":"ls"}`}},
	}})
	if n := a.repairToolPairs(); n != 1 {
		t.Fatalf("expected 1 repaired call, got %d", n)
	}
	h := a.History()
	last := h[len(h)-1]
	if last.Role != fantasy.MessageRoleTool {
		t.Fatalf("repair must append a tool message, got role %q", last.Role)
	}
	res, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](last.Content[0])
	if !ok || res.ToolCallID != "call_1" {
		t.Fatalf("repair must answer call_1, got %+v", last.Content[0])
	}
	if n := a.repairToolPairs(); n != 0 {
		t.Fatalf("a repaired pair must not be repaired twice, got %d", n)
	}
}

// The harness status line after a finished turn names the turn and the
// estimated context size.
func TestAgentEmitsStatusLine(t *testing.T) {
	var bodies []string
	dir := t.TempDir()
	var status string
	a := newAgentForTest(t, &bodies, dir, Config{OnStatus: func(s string) { status = s }})
	if _, err := a.Turn(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "turn 1") || !strings.Contains(status, "context ~") {
		t.Fatalf("status line must report turn and context, got %q", status)
	}
	if a.ContextTokens() <= 0 {
		t.Fatal("context estimate must be positive")
	}
}
