package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// PolicyRule 是按工具名和参数匹配的 ACL 规则。
// Args 的每个键都对应一个正则，匹配参数值字符串化后的结果；所有键都命中才算匹配。
type PolicyRule struct {
	Tool     string            `yaml:"tool"`     // 工具名通配符，例如 echo:*
	Args     map[string]string `yaml:"args"`     // 参数名 -> 正则
	Decision string            `yaml:"decision"` // allow | ask | deny
}

// Policy 对应 policy.yaml：简写的 allow/ask/deny 工具名列表、参数级 rules，
// 以及单条命令的调用次数上限。判定优先级为 deny > ask > allow，
// 未命中任何规则时默认放行。
type Policy struct {
	Allow          []string     `yaml:"allow"`             // 直接放行的工具名通配符
	Ask            []string     `yaml:"ask"`               // 需要人工审批的工具名通配符
	Deny           []string     `yaml:"deny"`              // 直接拒绝的工具名通配符
	Rules          []PolicyRule `yaml:"rules"`             // 参数级规则，优先于简写列表
	MaxCallsPerCmd int          `yaml:"max_calls_per_cmd"` // 单命令内同一工具的最大调用次数，0 表示不限制
}

// LoadPolicy 读取并校验 policy.yaml。
// 规则必须指定工具名和合法的 decision，避免拼写错误让策略静默失效。
func LoadPolicy(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Policy
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for i, r := range p.Rules {
		// 没有工具名的规则永远不会命中，视为配置错误。
		if r.Tool == "" {
			return nil, fmt.Errorf("rule %d: tool pattern required", i)
		}
		// 只接受三种决策，避免未知值被当成默认放行。
		switch r.Decision {
		case "allow", "ask", "deny":
		default:
			return nil, fmt.Errorf("rule %d: decision must be allow|ask|deny, got %q", i, r.Decision)
		}
	}
	return &p, nil
}
