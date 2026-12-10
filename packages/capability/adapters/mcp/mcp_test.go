package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func dialTestAdapter(t *testing.T) *Adapter {
	t.Helper()
	ctx := context.Background()
	s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "0.0.1"}, nil)
	type echoArgs struct {
		Message string `json:"message"`
	}
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "repeat a message"},
		func(_ context.Context, _ *sdk.CallToolRequest, args echoArgs) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "hi " + args.Message}}}, nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "fail", Description: "always fails"},
		func(_ context.Context, _ *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "boom"}}}, nil, nil
		})
	s.AddResource(&sdk.Resource{URI: "echo://data/greeting.txt", Name: "greeting"},
		func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: req.Params.URI, Text: "hello resource"}}}, nil
		})
	st, ct := sdk.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	a, err := Dial(ctx, "echo", ct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestAdapterListsToolsWithInputSchema(t *testing.T) {
	a := dialTestAdapter(t)
	tools, err := a.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(tools))
	}
	for _, tool := range tools {
		if tool.Name == "echo" && !strings.Contains(string(tool.InputSchema), "message") {
			t.Errorf("echo schema should mention message: %s", tool.InputSchema)
		}
	}
}

func TestAdapterInvokeReturnsText(t *testing.T) {
	a := dialTestAdapter(t)
	res, err := a.Invoke(context.Background(), "echo", json.RawMessage(`{"message":"bob"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || res.Text != "hi bob" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestAdapterInvokePropagatesIsError(t *testing.T) {
	a := dialTestAdapter(t)
	res, err := a.Invoke(context.Background(), "fail", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Text != "boom" {
		t.Fatalf("tool-level error must propagate: %+v", res)
	}
}

func TestAdapterListsAndReadsResources(t *testing.T) {
	a := dialTestAdapter(t)
	resources, err := a.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 1 || resources[0].URI != "echo://data/greeting.txt" {
		t.Fatalf("unexpected resources: %+v", resources)
	}
	data, err := a.ReadResource(context.Background(), "echo://data/greeting.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello resource" {
		t.Errorf("resource content: %q", data)
	}
}

func TestAdapterSkillsEmptyUntilSDKAboveSupports(t *testing.T) {
	a := dialTestAdapter(t)
	skills, err := a.Skills(context.Background())
	if err != nil || len(skills) != 0 {
		t.Fatalf("go-sdk v1.9.x has no skills API yet; want empty, got %v %v", skills, err)
	}
}
