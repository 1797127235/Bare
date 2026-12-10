package config

import (
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Profile 是按名字保存的模型配置，供命令行 --model 或会话内 /model 切换使用。
type Profile struct {
	Model   string `yaml:"model"`    // provider/model-id
	BaseURL string `yaml:"base_url"` // 覆盖提供商默认地址
	APIKey  string `yaml:"api_key"`  // 未设置时回退到提供商环境变量
}

// BareConfig 对应 config.yaml：先读全局 ~/.config/bare/config.yaml，
// 再用项目 .bare/config.yaml 中提供了值的字段覆盖。
type BareConfig struct {
	Model         string             `yaml:"model"`          // 默认模型或 profile 名
	Profiles      map[string]Profile `yaml:"profiles"`       // 命名模型配置
	Middleware    []string           `yaml:"middleware"`     // 默认中间件：trace、context_guard
	TimeoutSec    int                `yaml:"timeout_sec"`    // 单条 bash 命令的默认超时秒数
	TruncateBytes int                `yaml:"truncate_bytes"` // 输出落盘的字节阈值
	TruncateLines int                `yaml:"truncate_lines"` // 输出落盘的行数阈值
	Policy        string             `yaml:"policy"`         // policy.yaml 路径
}

// LoadBareConfig 依次加载全局与项目配置并合并。
// 文件不存在或 YAML 解析失败时跳过该层，不阻断启动。
func LoadBareConfig() *BareConfig {
	cfg := &BareConfig{}
	home, _ := os.UserHomeDir()
	for _, p := range []string{filepath.Join(home, ".config", "bare", "config.yaml"), filepath.Join(".bare", "config.yaml")} {
		// 全局配置在前，项目配置在后；后者覆盖前者。
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var layer BareConfig
		if yaml.Unmarshal(data, &layer) != nil {
			continue
		}
		mergeBare(cfg, &layer)
	}
	return cfg
}

// mergeBare 把 src 中已提供值的字段覆盖到 dst。
// 零值表示“本层没有配置”，因此不会清掉低优先级层的设置。
func mergeBare(dst, src *BareConfig) {
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.Profiles != nil {
		// profile 按名字合并，同名项由高优先级层覆盖。
		if dst.Profiles == nil {
			dst.Profiles = map[string]Profile{}
		}
		for k, v := range src.Profiles {
			dst.Profiles[k] = v
		}
	}
	if len(src.Middleware) > 0 {
		dst.Middleware = src.Middleware
	}
	if src.TimeoutSec > 0 {
		dst.TimeoutSec = src.TimeoutSec
	}
	if src.TruncateBytes > 0 {
		dst.TruncateBytes = src.TruncateBytes
	}
	if src.TruncateLines > 0 {
		dst.TruncateLines = src.TruncateLines
	}
	if src.Policy != "" {
		dst.Policy = src.Policy
	}
}
