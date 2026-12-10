// Package skill projects local SKILL.md directories as read-only skills.
package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/1797127235/bare/packages/capability/capability"
)

// Adapter scans configured roots for <root>/<name>/SKILL.md directories.
// Earlier roots win on name collisions (project config before user config).
type Adapter struct{ dirs []string }

// New creates a skill scanner over the given roots (missing roots ignored).
func New(dirs []string) *Adapter { return &Adapter{dirs: dirs} }

func (a *Adapter) Name() string                                             { return "skills" }
func (a *Adapter) Tools(context.Context) ([]capability.Tool, error)         { return nil, nil }
func (a *Adapter) Resources(context.Context) ([]capability.Resource, error) { return nil, nil }

func (a *Adapter) Skills(context.Context) ([]capability.Skill, error) {
	var out []capability.Skill
	seen := map[string]bool{}
	for _, root := range a.dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || seen[e.Name()] {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
				continue
			}
			seen[e.Name()] = true
			out = append(out, capability.Skill{Name: e.Name(), Dir: dir})
		}
	}
	return out, nil
}

func (a *Adapter) Invoke(context.Context, string, json.RawMessage) (capability.Result, error) {
	return capability.Result{}, fmt.Errorf("skills are read-only; read SKILL.md instead")
}

func (a *Adapter) ReadResource(context.Context, string) ([]byte, error) {
	return nil, fmt.Errorf("skill adapter exposes no resources")
}

func (a *Adapter) Close() error { return nil }
