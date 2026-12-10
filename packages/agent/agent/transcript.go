package agent

// The transcript is the context: what the file says is what the next request
// carries. Each turn is one user marker and one assistant marker (the shape
// contextguard validates); the user block holds that turn's user message as
// JSON, the assistant block holds every assistant and tool message of the turn
// as a JSON array. Pruning a turn is deleting its two blocks; editing text is
// editing the JSON. A file that no longer parses is not adopted.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"charm.land/fantasy"
)

var turnMarkerRe = regexp.MustCompile(`^<!-- bare:turn id=(\d+) role=(user|assistant|system) -->$`)

// isUserStart reports the message that opens a turn: a user message that
// carries no tool result (tool results are role tool, but a provider may
// fold them into a user message).
func isUserStart(m fantasy.Message) bool {
	if m.Role != fantasy.MessageRoleUser {
		return false
	}
	for _, p := range m.Content {
		switch p.(type) {
		case fantasy.ToolResultPart, *fantasy.ToolResultPart:
			return false
		}
	}
	return true
}

// renderTranscript writes the whole conversation in the transcript format.
func renderTranscript(session string, history []fantasy.Message) ([]byte, error) {
	if session == "" {
		session = "none" // contextguard requires a non-empty session in the header
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "<!-- bare:context v1 session=%s -->\n", session)
	var groups [][]fantasy.Message
	for _, m := range history {
		if len(groups) == 0 || isUserStart(m) {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], m)
	}
	for i, g := range groups {
		id := i + 1
		var user *fantasy.Message
		rest := []fantasy.Message{}
		for j := range g {
			if user == nil && isUserStart(g[j]) {
				user = &g[j]
				continue
			}
			rest = append(rest, g[j])
		}
		if user != nil {
			data, err := json.Marshal(user)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&b, "\n<!-- bare:turn id=%d role=user -->\n", id)
			b.Write(data)
			b.WriteByte('\n')
		}
		data, err := json.Marshal(rest)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "\n<!-- bare:turn id=%d role=assistant -->\n", id)
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// ParseTranscript reads a transcript back into messages. Anything before the
// first turn marker (the session header) is ignored.
// ParseTranscript reads the model-managed context file back into messages.
func ParseTranscript(data []byte) ([]fantasy.Message, error) {
	type block struct {
		role string
		body []string
	}
	var blocks []block
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if m := turnMarkerRe.FindStringSubmatch(t); m != nil {
			blocks = append(blocks, block{role: m[2]})
			continue
		}
		if len(blocks) == 0 {
			continue
		}
		blocks[len(blocks)-1].body = append(blocks[len(blocks)-1].body, line)
	}
	var out []fantasy.Message
	for _, bl := range blocks {
		body := strings.TrimSpace(strings.Join(bl.body, "\n"))
		switch bl.role {
		case "user":
			if body == "" {
				continue
			}
			var m fantasy.Message
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				return nil, fmt.Errorf("user block: %w", err)
			}
			out = append(out, m)
		case "assistant":
			if body == "" {
				continue
			}
			var ms []fantasy.Message
			if err := json.Unmarshal([]byte(body), &ms); err != nil {
				return nil, fmt.Errorf("assistant block: %w", err)
			}
			out = append(out, ms...)
		case "system":
			// Legacy or hand-written system notes: kept only when they parse.
			var m fantasy.Message
			if body != "" && json.Unmarshal([]byte(body), &m) == nil {
				out = append(out, m)
			}
		default:
			return nil, fmt.Errorf("unknown marker role %q", bl.role)
		}
	}
	return out, nil
}
