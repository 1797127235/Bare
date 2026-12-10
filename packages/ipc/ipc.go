// Package ipc defines the UDS invoke protocol shared by tool stubs
// (`bare __invoke`) and the daemon proxy, plus shell argument parsing.
package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Request is one invoke (or help) request over the UDS proxy.
type Request struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
	Help bool            `json:"help,omitempty"`
	// Decision is set by the policy middleware in-process; never trusted
	// from the wire (json:"-" keeps clients from spoofing it).
	Decision string `json:"-"`
}

// Response carries the result back to the stub process.
type Response struct {
	OK       bool   `json:"ok"`
	Text     string `json:"text,omitempty"`
	Error    string `json:"error,omitempty"`
	ExitCode int    `json:"exit_code"`
	Decision string `json:"decision,omitempty"`
}

// ParseArgs converts shell-style arguments into a JSON object:
// --key value, --key=value, --flag (boolean), --json '{...}', or stdin JSON.
func ParseArgs(argv []string, stdin io.Reader) (json.RawMessage, error) {
	if len(argv) == 0 {
		if stdin != nil {
			data, err := io.ReadAll(stdin)
			if err != nil {
				return nil, err
			}
			if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
				return objectJSON([]byte(trimmed))
			}
		}
		return json.RawMessage("{}"), nil
	}
	if argv[0] == "--json" {
		if len(argv) != 2 {
			return nil, fmt.Errorf("--json expects exactly one value")
		}
		return objectJSON([]byte(argv[1]))
	}
	m := map[string]any{}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") {
			return nil, fmt.Errorf("unexpected argument %q (expected --key)", arg)
		}
		key := strings.TrimPrefix(arg, "--")
		var val any
		if eq := strings.Index(key, "="); eq >= 0 {
			val = scalar(key[eq+1:])
			key = key[:eq]
		} else if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
			i++
			val = scalar(argv[i])
		} else {
			val = true
		}
		if key == "" {
			return nil, fmt.Errorf("empty key in %q", arg)
		}
		m[key] = val
	}
	return json.Marshal(m)
}

func scalar(s string) any {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	return s
}

func objectJSON(data []byte) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object: %w", err)
	}
	if m == nil {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(data), nil
}

// Call performs one request/response roundtrip over the daemon's unix socket.
func Call(ctx context.Context, sock string, req Request) (Response, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return Response{}, fmt.Errorf("connect to bare daemon: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Minute))
	}
	data, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return Response{}, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return Response{}, fmt.Errorf("read daemon response: %w", err)
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return Response{}, fmt.Errorf("decode daemon response: %w", err)
	}
	return resp, nil
}
