package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 同时解析 stdio（command）和 HTTP（url）两种 MCP 服务条目。
func TestLoadMCPStdioAndHTTPEntries(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "mcp.json")
	os.WriteFile(p, []byte(`{
	  "mcpServers": {
	    "echo": {"command": "/bin/echo-server", "args": ["--x"], "env": {"K": "V"}},
	    "remote": {"url": "https://example.com/mcp"}
	  }
	}`), 0644)
	cfg, err := LoadMCP(p)
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Servers["echo"]
	if e.Command != "/bin/echo-server" || len(e.Args) != 1 || e.Args[0] != "--x" || e.Env["K"] != "V" {
		t.Errorf("stdio entry parsed wrong: %+v", e)
	}
	if cfg.Servers["remote"].URL != "https://example.com/mcp" {
		t.Errorf("http entry parsed wrong: %+v", cfg.Servers["remote"])
	}
}

// 文件不存在时返回错误，而不是静默返回空配置。
func TestLoadMCPMissingFileFails(t *testing.T) {
	if _, err := LoadMCP(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

// 既没有 command 也没有 url 的条目无法启动，必须拒绝。
func TestLoadMCPRejectsEntryWithoutCommandOrURL(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "mcp.json")
	os.WriteFile(p, []byte(`{"mcpServers":{"bad":{}}}`), 0644)
	if _, err := LoadMCP(p); err == nil {
		t.Fatal("expected validation error for empty server entry")
	}
}
