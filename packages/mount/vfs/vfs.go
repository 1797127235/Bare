// Package vfs 从能力注册表构建与后端无关的命名空间树（$BARE_ROOT/）。
// FUSE 与 dirfs 后端共用这份投影。
package vfs

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/1797127235/bare/packages/capability/capability"
)

// Node 是投影命名空间中的一个条目。
type Node struct {
	Name     string
	Mode     fs.FileMode
	Data     []byte
	Children []*Node
	// Read 若不为空，供 FUSE 后端按需读取最新内容（命中短期缓存或工具执行后自动刷新）。
	Read func(ctx context.Context) ([]byte, error)
}

// IsDir 报告该节点是否为目录。
func (n *Node) IsDir() bool { return n.Mode.IsDir() }

// Options 保存嵌入工具桩的运行时路径。
type Options struct {
	BinPath   string
	SockPath  string
	SessionID string
	// LiveWritable 放宽 meter/trace 的模式，供 dirfs 降级后端使用：
	// 那里由 daemon 写真实文件（设计 §7）。FUSE 保持 0444/0555，
	// 并在内部处理写入。
	LiveWritable bool
	// ToolVisible 在 readdir 层隐藏未授权工具（设计 §4.3）；
	// 为 nil 表示全部可见。某个 server 的工具全被隐藏时，
	// 它的 resources 也会一起消失。
	ToolVisible func(name string) bool
}

func dir(name string, perm fs.FileMode) *Node { return &Node{Name: name, Mode: fs.ModeDir | perm} }
func file(name string, perm fs.FileMode, data []byte) *Node {
	return &Node{Name: name, Mode: perm, Data: data}
}

// Build 投影 tools/、resources/、skills/、context/、meter 与 trace/。
func Build(ctx context.Context, reg *capability.Registry, opts Options) (*Node, error) {
	snap := reg.Snapshot()
	root := dir("bare", 0755)

	visible := opts.ToolVisible
	if visible == nil {
		visible = func(string) bool { return true }
	}
	serverTools, serverVisible := map[string]int{}, map[string]int{}
	var searchEntries []SearchEntry
	tools := dir("tools", 0555)
	for _, t := range snap.Tools {
		srv := strings.SplitN(t.Name, ":", 2)[0]
		serverTools[srv]++
		if !visible(t.Name) {
			continue
		}
		serverVisible[srv]++
		tools.Children = append(tools.Children, file(t.Name, 0555, []byte(Stub(t, opts.BinPath, opts.SockPath))))
		searchEntries = append(searchEntries, SearchEntry{
			Kind: "tool",
			Path: "tools/" + t.Name,
			Name: t.Name,
			Desc: t.Description,
		})
	}

	resources := dir("resources", 0555)
	for _, pr := range snap.Resources {
		srv := strings.SplitN(pr.Path, "/", 2)[0]
		if serverTools[srv] > 0 && serverVisible[srv] == 0 {
			continue // server 完全未授权：连它的 resources 一起隐藏
		}
		data, err := reg.ReadResource(ctx, pr.Path)
		if err != nil {
			return nil, fmt.Errorf("read resource %s: %w", pr.Path, err)
		}
		resPath := pr.Path
		readFn := func(rctx context.Context) ([]byte, error) {
			return reg.ReadResource(rctx, resPath)
		}
		if err := insertResource(resources, pr.Path, data, readFn); err != nil {
			return nil, err
		}
		desc := strings.TrimSpace(pr.Description + " " + pr.URI)
		searchEntries = append(searchEntries, SearchEntry{
			Kind: "resource",
			Path: "resources/" + pr.Path,
			Name: pr.Name,
			Desc: desc,
		})
	}

	skills := dir("skills", 0555)
	for _, s := range snap.Skills {
		sub, err := fromDisk(s.Dir, s.Name)
		if err != nil {
			return nil, fmt.Errorf("skill %s: %w", s.Name, err)
		}
		skills.Children = append(skills.Children, sub)
		searchEntries = append(searchEntries, SearchEntry{
			Kind: "skill",
			Path: "skills/" + s.Name + "/SKILL.md",
			Name: s.Name,
			Desc: readSkillSummary(s.Dir),
		})
	}

	// 只有存在至少一个可见能力时，才在 tools/ 下投影内置 search 命令；
	// 策略把所有能力都隐藏时，tools/ 保持为空目录。
	if len(searchEntries) > 0 && opts.BinPath != "" {
		tools.Children = append(tools.Children, file("search", 0555, []byte(SearchStub(searchEntries, opts.BinPath))))
	}

	contextDir := dir("context", 0755)
	contextDir.Children = []*Node{
		file("transcript.md", 0644, []byte(TranscriptHeader(opts.SessionID))),
		file("last_error", 0444, nil),
		dir("snapshots", 0555),
	}

	meterMode, traceMode := fs.FileMode(0444), fs.FileMode(0555)
	if opts.LiveWritable {
		meterMode, traceMode = 0644, 0755
	}
	initialMeter, _ := json.MarshalIndent(struct {
		SessionID string `json:"session_id"`
		Calls     int    `json:"calls"`
		Errors    int    `json:"errors"`
	}{SessionID: opts.SessionID}, "", "  ")
	meter := file("meter", meterMode, append(initialMeter, '\n'))
	trace := dir("trace", traceMode)

	root.Children = []*Node{tools, resources, skills, contextDir, meter, trace}
	return root, nil
}

// TranscriptHeader 是 transcript.md 的初始内容（与状态初始化共用）。
func TranscriptHeader(session string) string {
	return fmt.Sprintf("<!-- bare:context v1 session=%s -->\n<!-- bare:turn id=0 role=system -->\nBare session context. Keep the header and turn markers intact when editing.\n", session)
}

// insertResource 创建中间的只读目录，以及一个接到动态读取器的只读资源叶子节点。
func insertResource(root *Node, path string, data []byte, readFn func(context.Context) ([]byte, error)) error {
	segs := strings.Split(path, "/")
	cur := root
	for _, seg := range segs[:len(segs)-1] {
		var next *Node
		for _, c := range cur.Children {
			if c.Name == seg {
				next = c
				break
			}
		}
		if next == nil {
			next = dir(seg, 0555)
			cur.Children = append(cur.Children, next)
		}
		if !next.IsDir() {
			return fmt.Errorf("resource path conflict at %q", seg)
		}
		cur = next
	}
	leaf := file(segs[len(segs)-1], 0444, data)
	leaf.Read = readFn
	cur.Children = append(cur.Children, leaf)
	return nil
}

// fromDisk 把技能目录复制成只读节点。
func fromDisk(root, name string) (*Node, error) {
	out := dir(name, 0555)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil // 绝不跟随符号链接跳出技能目录
		}
		parent := out
		segs := strings.Split(rel, string(filepath.Separator))
		for _, seg := range segs[:len(segs)-1] {
			var next *Node
			for _, c := range parent.Children {
				if c.Name == seg {
					next = c
					break
				}
			}
			if next == nil {
				next = dir(seg, 0555)
				parent.Children = append(parent.Children, next)
			}
			parent = next
		}
		leaf := segs[len(segs)-1]
		if d.IsDir() {
			parent.Children = append(parent.Children, dir(leaf, 0555))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		parent.Children = append(parent.Children, file(leaf, 0444, data))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
