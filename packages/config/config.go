// Package config 负责加载 Bare 的配置：标准格式的 mcp.json、config.yaml
// 与 policy.yaml。文件位置遵循 XDG 约定，项目级配置覆盖全局配置。
package config

import (
	"encoding/json"
	"fmt"
	"os"
)

// MCPServer 是标准 mcpServers 映射中的一项，描述一个 MCP 服务的启动方式。
// Command 与 URL 二选一：前者走 stdio 子进程，后者走 Streamable HTTP。
type MCPServer struct {
	Command string            `json:"command"` // stdio 模式的可执行文件
	Args    []string          `json:"args"`    // 传给 Command 的参数
	Env     map[string]string `json:"env"`     // 追加到子进程环境的键值对
	URL     string            `json:"url"`     // Streamable HTTP 模式的地址
}

// MCPConfig 是 mcp.json 的磁盘结构。
type MCPConfig struct {
	Servers map[string]MCPServer `json:"mcpServers"` // 以服务名为键
}

// LoadMCP 读取并校验 mcp.json。
// 每个服务必须提供 command 或 url，否则启动阶段无法建立连接。
func LoadMCP(path string) (*MCPConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg MCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, s := range cfg.Servers {
		// stdio 服务需要可执行文件，HTTP 服务需要地址。
		if s.Command == "" && s.URL == "" {
			return nil, fmt.Errorf("server %q: needs command or url", name)
		}
	}
	return &cfg, nil
}
