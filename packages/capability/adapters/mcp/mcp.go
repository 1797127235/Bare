// Package mcp adapts an MCP server (stdio or Streamable HTTP) into the
// capability model using the official modelcontextprotocol/go-sdk.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/1797127235/bare/packages/capability/capability"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config describes one MCP server (standard mcp.json entry).
type Config struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
	URL     string
}

// Adapter is a connected MCP server as a capability source.
type Adapter struct {
	name string
	cfg  Config
	sess *sdk.ClientSession
}

// New creates an unconnected adapter; call Connect before listing.
func New(cfg Config) *Adapter { return &Adapter{name: cfg.Name, cfg: cfg} }

// Connect starts the server subprocess (stdio) or HTTP session.
func (a *Adapter) Connect(ctx context.Context) error {
	t, err := a.transport()
	if err != nil {
		return err
	}
	sess, err := dial(ctx, t)
	if err != nil {
		return fmt.Errorf("mcp server %q: %w", a.name, err)
	}
	a.sess = sess
	return nil
}

// Dial connects over an arbitrary transport (used by tests / in-memory peers).
func Dial(ctx context.Context, name string, t sdk.Transport) (*Adapter, error) {
	sess, err := dial(ctx, t)
	if err != nil {
		return nil, err
	}
	return &Adapter{name: name, sess: sess}, nil
}

func dial(ctx context.Context, t sdk.Transport) (*sdk.ClientSession, error) {
	client := sdk.NewClient(&sdk.Implementation{Name: "bare", Version: "0.1.0"}, nil)
	return client.Connect(ctx, t, nil)
}

func (a *Adapter) transport() (sdk.Transport, error) {
	if a.cfg.URL != "" {
		return &sdk.StreamableClientTransport{Endpoint: a.cfg.URL}, nil
	}
	if a.cfg.Command == "" {
		return nil, fmt.Errorf("mcp server %q: needs command or url", a.name)
	}
	cmd := exec.Command(a.cfg.Command, a.cfg.Args...)
	cmd.Env = os.Environ()
	for k, v := range a.cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return &sdk.CommandTransport{Command: cmd}, nil
}

func (a *Adapter) Name() string { return a.name }

func (a *Adapter) Tools(ctx context.Context) ([]capability.Tool, error) {
	var out []capability.Tool
	var cursor string
	for {
		res, err := a.sess.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			schema, err := json.Marshal(t.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("tool %s: marshal schema: %w", t.Name, err)
			}
			out = append(out, capability.Tool{Name: t.Name, Description: t.Description, InputSchema: schema})
		}
		if res.NextCursor == "" {
			return out, nil
		}
		cursor = res.NextCursor
	}
}

func (a *Adapter) Resources(ctx context.Context) ([]capability.Resource, error) {
	var out []capability.Resource
	var cursor string
	for {
		res, err := a.sess.ListResources(ctx, &sdk.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, r := range res.Resources {
			out = append(out, capability.Resource{URI: r.URI, Name: r.Name, Description: r.Description, MIMEType: r.MIMEType})
		}
		if res.NextCursor == "" {
			return out, nil
		}
		cursor = res.NextCursor
	}
}

// Skills is empty: go-sdk v1.9.x does not expose the MCP skills API yet.
// Local SKILL.md directories are covered by the skill adapter.
func (a *Adapter) Skills(context.Context) ([]capability.Skill, error) { return nil, nil }

func (a *Adapter) Invoke(ctx context.Context, tool string, args json.RawMessage) (capability.Result, error) {
	var m map[string]any
	if len(args) > 0 {
		if err := json.Unmarshal(args, &m); err != nil {
			return capability.Result{}, fmt.Errorf("tool args must be a JSON object: %w", err)
		}
	}
	res, err := a.sess.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: m})
	if err != nil {
		return capability.Result{}, err
	}
	var texts []string
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			texts = append(texts, tc.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" && res.StructuredContent != nil {
		if data, err := json.Marshal(res.StructuredContent); err == nil {
			text = string(data)
		}
	}
	return capability.Result{Text: text, IsError: res.IsError}, nil
}

func (a *Adapter) ReadResource(ctx context.Context, uri string) ([]byte, error) {
	res, err := a.sess.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, c := range res.Contents {
		if c.Text != "" {
			out = append(out, []byte(c.Text)...)
		} else if len(c.Blob) > 0 {
			out = append(out, c.Blob...)
		}
	}
	return out, nil
}

func (a *Adapter) Close() error {
	if a.sess != nil {
		return a.sess.Close()
	}
	return nil
}
