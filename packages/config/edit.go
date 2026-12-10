package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// GlobalConfigPath is the user's config.yaml.
func GlobalConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "bare", "config.yaml")
}

// SaveProfile inserts or updates one profile in the global config.yaml while
// preserving unrelated keys and the existing API key when apiKey is empty or
// the masked placeholder.
func SaveProfile(name string, p Profile) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("profile name is empty")
	}
	path := GlobalConfigPath()
	root, err := readYAMLNode(path)
	if err != nil {
		return err
	}
	mapping := documentMapping(root)
	profiles := mappingValue(mapping, "profiles")
	if profiles == nil {
		profiles = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "profiles"}, profiles)
	}
	if profiles.Kind != yaml.MappingNode {
		return fmt.Errorf("profiles in %s is not a mapping", path)
	}
	entry := mappingValue(profiles, name)
	if entry == nil {
		entry = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		profiles.Content = append(profiles.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, entry)
	}
	if entry.Kind != yaml.MappingNode {
		return fmt.Errorf("profile %q is not a mapping", name)
	}
	setScalar(entry, "model", strings.TrimSpace(p.Model))
	setScalar(entry, "base_url", strings.TrimSpace(p.BaseURL))
	if p.APIKey != "" && p.APIKey != "__KEEP__" {
		setScalar(entry, "api_key", p.APIKey)
	}
	return writeYAMLNode(path, root)
}

// DeleteProfile removes one profile from the global config.yaml.
func DeleteProfile(name string) error {
	path := GlobalConfigPath()
	root, err := readYAMLNode(path)
	if err != nil {
		return err
	}
	mapping := documentMapping(root)
	profiles := mappingValue(mapping, "profiles")
	if profiles == nil || profiles.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(profiles.Content); i += 2 {
		if profiles.Content[i].Value == name {
			profiles.Content = append(profiles.Content[:i], profiles.Content[i+2:]...)
			return writeYAMLNode(path, root)
		}
	}
	return nil
}

func readYAMLNode(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			root := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
			return root, nil
		}
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	if len(root.Content) == 0 {
		root.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	return &root, nil
}

func documentMapping(root *yaml.Node) *yaml.Node {
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		return root.Content[0]
	}
	return root
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setScalar(m *yaml.Node, key, value string) {
	if value == "" {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func writeYAMLNode(path string, root *yaml.Node) error {
	data, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
