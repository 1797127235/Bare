// Package agent is the built-in minimal coding agent: one bash tool, a short
// system prompt, model-managed transcript and per-turn metering (design §5).
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/1797127235/bare/packages/agent/runner"
)

// MeterUpdater receives per-turn token usage (implemented by proxy.Server).
type MeterUpdater interface {
	AddTokens(input, output, reasoning, cacheRead, cacheCreation int64)
}

// TranscriptGuard validates and commits transcript writes (implemented by
// contextguard.Guard): CheckBoundary is the dirfs degradation check at the
// start of a turn, Commit is how the agent's own writes get validated and
// snapshotted.
type TranscriptGuard interface {
	CheckBoundary() error
	Commit(data []byte) error
}

// Config wires the agent to its runtime environment.
type Config struct {
	Model          fantasy.LanguageModel
	Runner         *runner.LocalRunner
	BareRoot       string
	Cwd            string
	TranscriptPath string
	LastErrorPath  string
	Meter          MeterUpdater
	Guard          TranscriptGuard
	SessionID      string
	AgentsMD       string
	MaxSteps       int
	// MaxRetries is the number of retries for one model request: 0 uses the
	// default (3), a negative value disables retries.
	MaxRetries int
	OnText     func(string)
	OnDelta    func(string) // token-level streaming; when set, Turn uses Stream
	OnOutput   func(string) // live bash stdout/stderr chunks
	OnCommand  func(string)
	// OnRetry is called before a retry waits (delay is how long it will wait).
	OnRetry func(err error, delay time.Duration)
	// OnStatus receives the one-line harness status after every finished turn.
	OnStatus func(string)
}

// TurnResult is one completed user turn.
type TurnResult struct {
	Text  string
	Usage fantasy.Usage
	Steps int
	// ContextTokens is the estimated size of what the next request will carry.
	ContextTokens int
}

// Agent keeps conversation history and drives the fantasy agent loop.
type Agent struct {
	cfg      Config
	model    fantasy.LanguageModel
	history  []fantasy.Message
	prompt   string
	turn     int
	started  time.Time
	inTokens int64
	outTok   int64
	cached   int64
	// lastSaved is the transcript as the agent last wrote it; a file that
	// differs was edited by the model and is adopted at the next turn.
	lastSaved []byte
}

// New builds the agent and its system prompt (~200 words, design §5.2).
func New(cfg Config) *Agent {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 50
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 3 // default; a negative value disables retries
	}
	a := &Agent{cfg: cfg, model: cfg.Model, started: time.Now()}
	var b strings.Builder
	fmt.Fprintf(&b, `You are Bare, a minimal coding agent. You act through exactly one tool: bash.

Working directory: %s (cwd persists across commands; use pwd to check).
Capability namespace: $BARE_ROOT = %s
  tools/      executable controlled tools; cat a tool for docs, run it to call
              (use tools/search <query> to search tools, resources, and skills).
  resources/  read-only data sources (cached briefly; auto-refreshed after tool calls).
  skills/     read-only skill packs; read SKILL.md before using one.
  context/transcript.md  your context, as JSON: one user block and one assistant
                 block per turn. What the file says is what is sent next.
  meter       live token/cost/call stats.
  trace/      audit log of controlled tool calls.

Discover with ls/cat; call tools by executing them; compose with pipes.
Use native Unix tools (rg, sed, git, compilers, test runners) for code work.
Large outputs are spilled to files; grep/sed them instead of re-running.
You manage your own context: delete whole turn blocks from
context/transcript.md to prune history, or edit the JSON text in place. Keep the
session header and the turn markers; a file that stops parsing is ignored.
End each turn with a short summary of what you did.
`, cfg.Cwd, cfg.BareRoot)
	if cfg.AgentsMD != "" {
		b.WriteString("\nProject conventions (AGENTS.md):\n" + cfg.AgentsMD + "\n")
	}
	a.prompt = b.String()
	return a
}

// SetModel swaps the model (for /model).
func (a *Agent) SetModel(m fantasy.LanguageModel) { a.model = m }

// History exposes the conversation so callers can compact or inspect it.
func (a *Agent) History() []fantasy.Message { return a.history }

// SetHistory replaces the conversation (used by compaction).
func (a *Agent) SetHistory(h []fantasy.Message) { a.history = h }

// Prompt returns the system prompt (used by compaction estimates).
func (a *Agent) Prompt() string { return a.prompt }

// TurnNumber is the id of the last started turn.
func (a *Agent) TurnNumber() int { return a.turn }

type bashInput struct {
	Command    string `json:"command" jsonschema:"the bash command to run"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"optional timeout in seconds (default 120)"`
}

// Turn runs one user turn through the model + bash loop.
func (a *Agent) Turn(ctx context.Context, input string) (*TurnResult, error) {
	a.turn++
	a.cfg.Runner.SetTurn(fmt.Sprintf("t%04d", a.turn))
	a.cfg.Runner.OnOutput = a.cfg.OnOutput

	// dirfs degradation: writes were not intercepted, so validate at the
	// turn boundary and restore the last snapshot if corrupted.
	if a.cfg.Guard != nil {
		a.cfg.Guard.CheckBoundary()
	}

	// Surface rejected context writes that the shell may have swallowed
	// (design §4.3 item 4), then clear the note.
	if a.cfg.LastErrorPath != "" {
		if data, err := os.ReadFile(a.cfg.LastErrorPath); err == nil && len(bytes.TrimSpace(data)) > 0 {
			input = "[system note: your previous write to context/transcript.md was rejected: " +
				strings.TrimSpace(string(data)) + "]\n\n" + input
			clearFile(a.cfg.LastErrorPath)
		}
	}

	// The model may have edited its own context since the last turn.
	a.loadTranscriptIfEdited()

	// A turn that died mid-flight can leave tool calls without results; the
	// next request would be invalid, so they get an error result first.
	if n := a.repairToolPairs(); n > 0 {
		a.note(fmt.Sprintf("[harness] %d tool call(s) had no result because the agent stopped before they returned; "+
			"each got an error result. Re-run them if still needed.", n))
	}

	// The user message is only kept once the turn succeeds: a failed request
	// must not leave a dangling user message in front of the next one.
	base := len(a.history)
	a.history = append(a.history, fantasy.NewUserMessage(input))

	bashTool := fantasy.NewAgentTool("bash",
		"Run a bash command. Returns exit code, stdout, stderr and cwd; large outputs spill to a file.",
		func(ctx context.Context, in bashInput, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if a.cfg.OnCommand != nil {
				a.cfg.OnCommand(in.Command)
			}
			res, err := a.cfg.Runner.Run(ctx, runner.Request{Command: in.Command, TimeoutSec: in.TimeoutSec})
			if err != nil {
				return fantasy.NewTextErrorResponse("runner error: " + err.Error()), nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
			if res.TimedOut {
				b.WriteString("timed_out: true\n")
			}
			fmt.Fprintf(&b, "cwd: %s\n", res.FinalCwd)
			if res.SpillPath != "" {
				fmt.Fprintf(&b, "full_output: %s\n", res.SpillPath)
			}
			b.WriteString("$ stdout\n" + res.Stdout)
			if res.Stderr != "" {
				b.WriteString("\n$ stderr\n" + res.Stderr)
			}
			if res.ExitCode != 0 {
				return fantasy.NewTextErrorResponse(b.String()), nil
			}
			return fantasy.NewTextResponse(b.String()), nil
		})

	maxRetries := a.cfg.MaxRetries
	ag := fantasy.NewAgent(a.model,
		fantasy.WithSystemPrompt(a.prompt),
		fantasy.WithTools(bashTool),
		fantasy.WithMaxRetries(maxRetries),
		fantasy.WithOnRetry(a.onRetry))
	var res *fantasy.AgentResult
	var err error
	if a.cfg.OnDelta != nil {
		res, err = ag.Stream(ctx, fantasy.AgentStreamCall{
			Messages:   a.history,
			StopWhen:   []fantasy.StopCondition{fantasy.StepCountIs(a.cfg.MaxSteps)},
			MaxRetries: &maxRetries,
			OnRetry:    a.onRetry,
			OnTextDelta: func(_, text string) error {
				a.cfg.OnDelta(text)
				return nil
			},
		})
	} else {
		res, err = ag.Generate(ctx, fantasy.AgentCall{
			Messages:   a.history,
			StopWhen:   []fantasy.StopCondition{fantasy.StepCountIs(a.cfg.MaxSteps)},
			MaxRetries: &maxRetries,
			OnRetry:    a.onRetry,
		})
	}
	if err != nil {
		a.history = a.history[:base]
		return nil, err
	}
	for _, st := range res.Steps {
		for _, m := range st.Messages {
			a.history = append(a.history, m)
		}
	}
	text := res.Response.Content.Text()
	a.saveTranscript()
	u := res.TotalUsage
	a.inTokens += u.InputTokens
	a.outTok += u.OutputTokens
	a.cached += u.CacheReadTokens
	if a.cfg.Meter != nil {
		a.cfg.Meter.AddTokens(u.InputTokens, u.OutputTokens, u.ReasoningTokens, u.CacheReadTokens, u.CacheCreationTokens)
	}
	if a.cfg.OnText != nil && a.cfg.OnDelta == nil {
		a.cfg.OnText(text)
	}
	out := &TurnResult{Text: text, Usage: u, Steps: len(res.Steps), ContextTokens: a.ContextTokens()}
	if a.cfg.OnStatus != nil {
		a.cfg.OnStatus(a.statusLine(out.ContextTokens))
	}
	return out, nil
}

// ContextTokens estimates what the next request will carry (chars/4, the
// same rough rule FreeHand's compaction uses).
func (a *Agent) ContextTokens() int {
	n := len(a.prompt)
	for _, m := range a.history {
		for _, p := range m.Content {
			switch v := p.(type) {
			case fantasy.TextPart:
				n += len(v.Text)
			case fantasy.ToolCallPart:
				n += len(v.Input)
			case fantasy.ToolResultPart:
				if t, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](v.Output); ok {
					n += len(t.Text)
				} else if e, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](v.Output); ok && e.Error != nil {
					n += len(e.Error.Error())
				}
			}
		}
	}
	return (n + 3) / 4
}

func (a *Agent) statusLine(contextTokens int) string {
	return fmt.Sprintf("[harness] turn %d | context ~%d tokens | total in %d (cached %d) out %d | %.1f min elapsed",
		a.turn, contextTokens, a.inTokens, a.cached, a.outTok, time.Since(a.started).Minutes())
}

func (a *Agent) onRetry(err *fantasy.ProviderError, delay time.Duration) {
	if a.cfg.OnRetry != nil {
		a.cfg.OnRetry(err, delay)
		return
	}
	a.note(fmt.Sprintf("[harness] model request failed (%v); retrying in %s", err, delay.Round(time.Millisecond)))
}

// note prints a harness message on stderr: it is for the person, never part
// of the model's context.
func (a *Agent) note(msg string) { fmt.Fprintln(os.Stderr, msg) }

// repairToolPairs gives every tool call that never got a result an error
// result, so the next request is valid (FreeHand's repair_tool_pairs).
func (a *Agent) repairToolPairs() int {
	var order []string
	calls := map[string]bool{}
	results := map[string]bool{}
	for _, m := range a.history {
		for _, p := range m.Content {
			switch v := p.(type) {
			case fantasy.ToolCallPart:
				if !calls[v.ToolCallID] && !results[v.ToolCallID] {
					calls[v.ToolCallID] = true
					order = append(order, v.ToolCallID)
				}
			case *fantasy.ToolCallPart:
				if !calls[v.ToolCallID] && !results[v.ToolCallID] {
					calls[v.ToolCallID] = true
					order = append(order, v.ToolCallID)
				}
			case fantasy.ToolResultPart:
				results[v.ToolCallID] = true
			case *fantasy.ToolResultPart:
				results[v.ToolCallID] = true
			}
		}
	}
	var missing []string
	for _, id := range order {
		if !results[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return 0
	}
	parts := make([]fantasy.MessagePart, 0, len(missing))
	for _, id := range missing {
		parts = append(parts, fantasy.ToolResultPart{
			ToolCallID: id,
			Output: fantasy.ToolResultOutputContentError{
				Error: errors.New("no result: the agent stopped before this tool call returned"),
			},
		})
	}
	a.history = append(a.history, fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts})
	return len(missing)
}

// saveTranscript writes the whole conversation, so the file is the context.
// With a guard the write is validated and snapshotted; without one it is an
// atomic replace.
func (a *Agent) saveTranscript() {
	if a.cfg.TranscriptPath == "" {
		return
	}
	data, err := renderTranscript(a.cfg.SessionID, a.history)
	if err != nil {
		a.note("[harness] could not render the transcript: " + err.Error())
		return
	}
	if a.cfg.Guard != nil {
		if err := a.cfg.Guard.Commit(data); err != nil {
			a.note("[harness] transcript write rejected: " + err.Error())
			return
		}
	} else {
		tmp := a.cfg.TranscriptPath + ".tmp"
		if err := os.WriteFile(tmp, data, 0644); err != nil || os.Rename(tmp, a.cfg.TranscriptPath) != nil {
			a.note("[harness] could not write the transcript")
			return
		}
	}
	a.lastSaved = data
}

// loadTranscriptIfEdited adopts the model's edited transcript: what the file
// says becomes the context. A file that no longer parses is left alone and the
// in-memory history is used instead (the next save overwrites it).
func (a *Agent) loadTranscriptIfEdited() {
	if a.cfg.TranscriptPath == "" {
		return
	}
	data, err := os.ReadFile(a.cfg.TranscriptPath)
	if err != nil || bytes.Equal(data, a.lastSaved) {
		return
	}
	msgs, perr := ParseTranscript(data)
	first := a.lastSaved == nil // nothing written yet: adopt what is there, quietly
	if perr != nil {
		a.lastSaved = data // do not try again; the next save replaces the file
		a.note("[harness] context/transcript.md was edited but could not be loaded (" + perr.Error() +
			"); the previous context is used.")
		return
	}
	before := len(a.history)
	a.history = msgs
	a.lastSaved = data
	if !first {
		a.note(fmt.Sprintf("[harness] loaded your edited context/transcript.md (%d -> %d messages).", before, len(msgs)))
	}
}

// clearFile empties a possibly read-only file via atomic replace.
func clearFile(path string) {
	tmp := path + ".tmp"
	if os.WriteFile(tmp, nil, 0644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// ReloadTranscript adopts the current context file as history. It is used by
// frontends that restore a context snapshot between turns.
func (a *Agent) ReloadTranscript() error {
	if a.cfg.TranscriptPath == "" {
		return errors.New("session has no transcript")
	}
	data, err := os.ReadFile(a.cfg.TranscriptPath)
	if err != nil {
		return err
	}
	msgs, err := ParseTranscript(data)
	if err != nil {
		return err
	}
	a.history = msgs
	a.lastSaved = data
	return nil
}
