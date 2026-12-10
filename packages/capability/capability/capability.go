// Package capability defines the unified capability model (tools, resources,
// skills) and the registry that projects multi-source adapters into one
// namespace with per-source name prefixing.
package capability

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Tool is a callable capability. Name is the projected name (e.g. "echo:echo").
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// Resource is a read-only data source exposed by an adapter.
type Resource struct {
	URI         string
	Name        string
	Description string
	MIMEType    string
}

// Skill is a local SKILL.md directory projected read-only.
type Skill struct {
	Name string
	Dir  string
}

// Result is the outcome of a tool invocation.
type Result struct {
	Text    string
	IsError bool
}

// Adapter is one capability source (MCP server, local skills, custom tools).
type Adapter interface {
	Name() string
	Tools(ctx context.Context) ([]Tool, error)
	Resources(ctx context.Context) ([]Resource, error)
	Skills(ctx context.Context) ([]Skill, error)
	Invoke(ctx context.Context, tool string, args json.RawMessage) (Result, error)
	ReadResource(ctx context.Context, uri string) ([]byte, error)
	Close() error
}

// ProjectedResource pairs a resource with its namespace path under resources/.
type ProjectedResource struct {
	Path string
	Resource
}

// Snapshot is the materializable view of all registered capabilities.
type Snapshot struct {
	Tools     []Tool
	Resources []ProjectedResource
	Skills    []Skill
}

type toolRef struct {
	adapter Adapter
	orig    string
	tool    Tool
}

type resRef struct {
	adapter Adapter
	uri     string
}

// Registry merges adapters into one namespace and dispatches calls back to the
// originating adapter using original (unprefixed) names.
type Registry struct {
	tools     map[string]toolRef
	resources map[string]resRef
	snap      Snapshot
	cache     *resourceCache

	mu           sync.RWMutex
	onInvalidate func(adapter string)
}

// New lists capabilities from every adapter and builds the projected namespace.
func New(ctx context.Context, adapters ...Adapter) (*Registry, error) {
	r := &Registry{
		tools:     map[string]toolRef{},
		resources: map[string]resRef{},
		cache:     newResourceCache(DefaultResourceCacheTTL),
	}
	seenAdapter := map[string]bool{}
	seenSkill := map[string]bool{}
	for _, a := range adapters {
		if seenAdapter[a.Name()] {
			return nil, fmt.Errorf("duplicate adapter name %q", a.Name())
		}
		seenAdapter[a.Name()] = true

		tools, err := a.Tools(ctx)
		if err != nil {
			return nil, fmt.Errorf("adapter %s: list tools: %w", a.Name(), err)
		}
		for _, t := range tools {
			name := a.Name() + ":" + t.Name
			if _, dup := r.tools[name]; dup {
				return nil, fmt.Errorf("duplicate tool %q", name)
			}
			projected := t
			projected.Name = name
			r.tools[name] = toolRef{adapter: a, orig: t.Name, tool: projected}
			r.snap.Tools = append(r.snap.Tools, projected)
		}

		resources, err := a.Resources(ctx)
		if err != nil {
			return nil, fmt.Errorf("adapter %s: list resources: %w", a.Name(), err)
		}
		for _, res := range resources {
			path := resourcePath(a.Name(), res.URI)
			if _, dup := r.resources[path]; dup {
				return nil, fmt.Errorf("duplicate resource path %q", path)
			}
			r.resources[path] = resRef{adapter: a, uri: res.URI}
			r.snap.Resources = append(r.snap.Resources, ProjectedResource{Path: path, Resource: res})
		}

		skills, err := a.Skills(ctx)
		if err != nil {
			return nil, fmt.Errorf("adapter %s: list skills: %w", a.Name(), err)
		}
		for _, s := range skills {
			if seenSkill[s.Name] {
				continue // first source wins on skill name collisions
			}
			seenSkill[s.Name] = true
			r.snap.Skills = append(r.snap.Skills, s)
		}
	}
	return r, nil
}

// Snapshot returns the projected namespace view.
func (r *Registry) Snapshot() Snapshot { return r.snap }

// SetResourceCacheTTL 调整资料缓存的保鲜时间（<=0 表示关闭缓存）。
func (r *Registry) SetResourceCacheTTL(ttl time.Duration) { r.cache.setTTL(ttl) }

// SetOnInvalidate 注册“某服务的资料缓存被清空后”的回调（例如供降级目录模式刷新磁盘文件）。
func (r *Registry) SetOnInvalidate(fn func(adapter string)) {
	r.mu.Lock()
	r.onInvalidate = fn
	r.mu.Unlock()
}

// InvalidateAdapter 立刻清空指定服务名下的全部资料缓存，并通知已注册的回调。
func (r *Registry) InvalidateAdapter(adapter string) {
	r.cache.invalidateAdapter(adapter)
	r.mu.RLock()
	fn := r.onInvalidate
	r.mu.RUnlock()
	if fn != nil {
		fn(adapter)
	}
}

// AdapterResources 返回指定外部服务挂载出来的所有资料相对路径。
func (r *Registry) AdapterResources(adapter string) []string {
	var paths []string
	for _, pr := range r.snap.Resources {
		if ref, ok := r.resources[pr.Path]; ok && ref.adapter.Name() == adapter {
			paths = append(paths, pr.Path)
		}
	}
	return paths
}

// Invoke dispatches a projected tool name to its adapter with the original name.
// 只要工具跑完（不管成功还是报错，远程数据都可能已经被改过），自动清掉所属服务的资料缓存，
// 防止接下来再读资料时看到改之前的旧内容。
func (r *Registry) Invoke(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	ref, ok := r.tools[name]
	if !ok {
		return Result{}, fmt.Errorf("unknown tool %q", name)
	}
	defer r.InvalidateAdapter(ref.adapter.Name())
	return ref.adapter.Invoke(ctx, ref.orig, args)
}

// ReadResource dispatches a projected resource path to its adapter's URI,
// serving fresh results from the short-lived per-adapter cache when available.
func (r *Registry) ReadResource(ctx context.Context, path string) ([]byte, error) {
	ref, ok := r.resources[path]
	if !ok {
		return nil, fmt.Errorf("unknown resource %q", path)
	}
	adapterName := ref.adapter.Name()
	if cached, hit := r.cache.get(adapterName, path); hit {
		return cached, nil
	}
	data, err := ref.adapter.ReadResource(ctx, ref.uri)
	if err != nil {
		return nil, err
	}
	r.cache.put(adapterName, path, data)
	return data, nil
}

// Doc returns the human-readable documentation shown by `cat`/`--help`.
func (r *Registry) Doc(name string) (string, bool) {
	ref, ok := r.tools[name]
	if !ok {
		return "", false
	}
	return strings.Join(ToolDoc(ref.tool), "\n"), true
}

// ToolDoc formats tool documentation lines (shared by stubs and --help).
func ToolDoc(t Tool) []string {
	schema := string(t.InputSchema)
	if schema == "" {
		schema = "{}"
	}
	desc := strings.ReplaceAll(t.Description, "\n", " ")
	return []string{
		"tool: " + t.Name,
		"description: " + desc,
		"input schema: " + schema,
		"usage:",
		"  " + t.Name + " --key value ...",
		"  " + t.Name + " --json '{...}'",
		"  echo '{...}' | " + t.Name,
	}
}

// resourcePath maps a resource URI to <server>/<cleaned-uri-path>.
func resourcePath(server, uri string) string {
	p := uri
	if i := strings.Index(p, "://"); i >= 0 {
		p = p[i+3:]
	}
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			continue
		}
		segs = append(segs, s)
	}
	if len(segs) == 0 {
		segs = []string{"resource"}
	}
	return server + "/" + strings.Join(segs, "/")
}
