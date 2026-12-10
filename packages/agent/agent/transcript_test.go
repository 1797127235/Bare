package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// The transcript round-trips: what the agent writes, the parser reads back.
func TestTranscriptRoundTrip(t *testing.T) {
	history := []fantasy.Message{
		fantasy.NewUserMessage("do the thing"),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "looking"},
			fantasy.ToolCallPart{ToolCallID: "call_1", ToolName: "bash", Input: `{"command":"ls"}`},
		}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{ToolCallID: "call_1", Output: fantasy.ToolResultOutputContentText{Text: "a.txt"}},
		}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "done"}}},
		fantasy.NewUserMessage("next"),
	}
	data, err := renderTranscript("s1", history)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "<!-- bare:context v1 session=s1 -->") {
		t.Fatalf("header missing:\n%s", data)
	}
	back, err := ParseTranscript(data)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(history)
	got, _ := json.Marshal(back)
	if string(want) != string(got) {
		t.Fatalf("round trip changed the conversation:\nwant %s\ngot  %s", want, got)
	}
}

// The model prunes its own context: what the file says is what is sent next.
func TestAgentAdoptsEditedTranscript(t *testing.T) {
	var bodies []string
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.md")
	os.WriteFile(transcript, []byte("<!-- bare:context v1 session=s1 -->\n"), 0644)
	a := newAgentForTest(t, &bodies, dir, Config{TranscriptPath: transcript, SessionID: "s1"})
	if _, err := a.Turn(context.Background(), "first request"); err != nil {
		t.Fatal(err)
	}
	// the model deletes every turn block: history is pruned to nothing
	if err := os.WriteFile(transcript, []byte("<!-- bare:context v1 session=s1 -->\n"), 0644); err != nil {
		t.Fatal(err)
	}
	from := len(bodies)
	if _, err := a.Turn(context.Background(), "second request"); err != nil {
		t.Fatal(err)
	}
	for i, b := range bodies[from:] {
		if strings.Contains(b, "first request") {
			t.Fatalf("request %d still carries the pruned turn: %s", from+i, b)
		}
	}
}

// A transcript that no longer parses is not adopted: the in-memory context is
// kept and the next save rewrites the file.
func TestAgentKeepsHistoryWhenTranscriptIsBroken(t *testing.T) {
	var bodies []string
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.md")
	os.WriteFile(transcript, []byte("<!-- bare:context v1 session=s1 -->\n"), 0644)
	a := newAgentForTest(t, &bodies, dir, Config{TranscriptPath: transcript, SessionID: "s1"})
	if _, err := a.Turn(context.Background(), "first request"); err != nil {
		t.Fatal(err)
	}
	broken := "<!-- bare:context v1 session=s1 -->\n<!-- bare:turn id=1 role=user -->\n{not json\n"
	if err := os.WriteFile(transcript, []byte(broken), 0644); err != nil {
		t.Fatal(err)
	}
	from := len(bodies)
	if _, err := a.Turn(context.Background(), "second request"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range bodies[from:] {
		if strings.Contains(b, "first request") {
			found = true
		}
	}
	if !found {
		t.Fatal("a broken transcript must not drop the previous context")
	}
	data, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseTranscript(data); err != nil {
		t.Fatalf("the agent must rewrite a parseable transcript: %v", err)
	}
}
