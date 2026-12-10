// Command echo-server is a tiny MCP server for demos and e2e tests:
// tools echo/add plus one text resource, served over stdio.
package main

import (
	"context"
	"fmt"
	"log"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "0.1.0"}, nil)

	type echoArgs struct {
		Message string `json:"message" jsonschema:"message to repeat"`
	}
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "repeat a message"},
		func(_ context.Context, _ *sdk.CallToolRequest, args echoArgs) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "hi " + args.Message}}}, nil, nil
		})

	type addArgs struct {
		A float64 `json:"a" jsonschema:"first number"`
		B float64 `json:"b" jsonschema:"second number"`
	}
	sdk.AddTool(s, &sdk.Tool{Name: "add", Description: "add two numbers"},
		func(_ context.Context, _ *sdk.CallToolRequest, args addArgs) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: fmt.Sprintf("%g", args.A+args.B)}}}, nil, nil
		})

	s.AddResource(&sdk.Resource{URI: "echo://data/greeting.txt", Name: "greeting", MIMEType: "text/plain"},
		func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: req.Params.URI, Text: "hello from echo server"}}}, nil
		})

	if err := s.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
