package vfs

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/1797127235/bare/packages/capability/capability"
)

type fakeAdapter struct{ skillDir string }

func (f *fakeAdapter) Name() string { return "echo" }
func (f *fakeAdapter) Tools(context.Context) ([]capability.Tool, error) {
	return []capability.Tool{{Name: "echo", Description: "repeat", InputSchema: json.RawMessage(`{"type":"object"}`)}}, nil
}
func (f *fakeAdapter) Resources(context.Context) ([]capability.Resource, error) {
	return []capability.Resource{{URI: "echo://data/greeting.txt", Name: "greeting"}}, nil
}
func (f *fakeAdapter) Skills(context.Context) ([]capability.Skill, error) {
	if f.skillDir == "" {
		return nil, nil
	}
	return []capability.Skill{{Name: "demo", Dir: f.skillDir}}, nil
}
func (f *fakeAdapter) Invoke(context.Context, string, json.RawMessage) (capability.Result, error) {
	return capability.Result{}, nil
}
func (f *fakeAdapter) ReadResource(_ context.Context, uri string) ([]byte, error) {
	return []byte("hello resource"), nil
}
func (f *fakeAdapter) Close() error { return nil }

func buildTree(t *testing.T, skillDir string) *Node {
	t.Helper()
	reg, err := capability.New(context.Background(), &fakeAdapter{skillDir: skillDir})
	if err != nil {
		t.Fatal(err)
	}
	root, err := Build(context.Background(), reg, Options{
		BinPath: "/usr/bin/bare", SockPath: "/tmp/bare.sock", SessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func find(t *testing.T, root *Node, path string) *Node {
	t.Helper()
	cur := root
	for _, seg := range strings.Split(path, "/") {
		var next *Node
		for _, c := range cur.Children {
			if c.Name == seg {
				next = c
				break
			}
		}
		if next == nil {
			t.Fatalf("node %q not found (at %q)", path, seg)
		}
		cur = next
	}
	return cur
}

func TestBuildProjectsNamespaceSkeleton(t *testing.T) {
	root := buildTree(t, "")
	for _, path := range []string{"tools", "resources", "skills", "context", "context/snapshots", "trace", "meter"} {
		find(t, root, path)
	}
	transcript := find(t, root, "context/transcript.md")
	if transcript.Mode.Perm() != 0644 {
		t.Errorf("transcript mode: want 0644, got %o", transcript.Mode.Perm())
	}
	if find(t, root, "context/last_error").Mode.Perm() != 0444 {
		t.Error("last_error should be read-only")
	}
}

func TestBuildToolStubIsExecutableAndCallsProxy(t *testing.T) {
	root := buildTree(t, "")
	stub := find(t, root, "tools/echo:echo")
	if stub.Mode.Perm() != 0555 {
		t.Errorf("stub mode: want 0555, got %o", stub.Mode.Perm())
	}
	body := string(stub.Data)
	if !strings.HasPrefix(body, "#!/bin/sh\n") {
		t.Error("stub must start with shebang")
	}
	wantExec := "exec '/usr/bin/bare' __invoke --sock '/tmp/bare.sock' --tool 'echo:echo' -- \"$@\""
	if !strings.Contains(body, wantExec) {
		t.Errorf("stub missing exec line %q:\n%s", wantExec, body)
	}
	if !strings.Contains(body, "# description: repeat") {
		t.Errorf("stub should embed docs as comments:\n%s", body)
	}
}

func TestBuildResourceContentIsFetchedReadOnly(t *testing.T) {
	root := buildTree(t, "")
	n := find(t, root, "resources/echo/data/greeting.txt")
	if string(n.Data) != "hello resource" {
		t.Errorf("resource content: got %q", n.Data)
	}
	if n.Mode.Perm() != 0444 {
		t.Errorf("resource mode: want 0444, got %o", n.Mode.Perm())
	}
}

func TestBuildCopiesSkillDirReadOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# demo"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "file.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	root := buildTree(t, dir)
	skill := find(t, root, "skills/demo/SKILL.md")
	if string(skill.Data) != "# demo" || skill.Mode.Perm() != 0444 {
		t.Errorf("SKILL.md should be copied read-only, got %o %q", skill.Mode.Perm(), skill.Data)
	}
	sub := find(t, root, "skills/demo/sub/file.txt")
	if string(sub.Data) != "x" {
		t.Error("nested skill file should be copied")
	}
	if find(t, root, "skills/demo").Mode.Perm() != 0555 {
		t.Error("skill dir should be read-only")
	}
}

func TestBuildLiveWritableRelaxesMeterAndTrace(t *testing.T) {
	reg, err := capability.New(context.Background(), &fakeAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := Build(context.Background(), reg, Options{SessionID: "s1", LiveWritable: true})
	if err != nil {
		t.Fatal(err)
	}
	if find(t, root, "meter").Mode.Perm() != 0644 {
		t.Error("dirfs backend needs writable meter")
	}
	if find(t, root, "trace").Mode.Perm() != 0755 {
		t.Error("dirfs backend needs writable trace dir")
	}
}

func TestNodeDirDetection(t *testing.T) {
	root := buildTree(t, "")
	if !find(t, root, "tools").IsDir() {
		t.Error("tools should be a dir")
	}
	if find(t, root, "meter").IsDir() {
		t.Error("meter should be a file")
	}
	var _ fs.FileMode = root.Mode
}

func TestBuildSearchStubRespectsVisibilityAndSearchesLocally(t *testing.T) {
	skillDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Reviewer\nChecks Go diffs carefully.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	reg, err := capability.New(context.Background(), &fakeAdapter{skillDir: skillDir})
	if err != nil {
		t.Fatal(err)
	}
	root, err := Build(context.Background(), reg, Options{
		BinPath: "/usr/bin/bare", SockPath: "/tmp/bare.sock", SessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	searchNode := find(t, root, "tools/search")
	if searchNode.Mode.Perm() != 0555 {
		t.Fatalf("tools/search mode: want 0555, got %o", searchNode.Mode.Perm())
	}
	entries, err := ParseSearchManifest(searchNode.Data)
	if err != nil {
		t.Fatal(err)
	}
	// 默认搜索命中工具、资料、技能。
	all, _, err := RunSearch(entries, []string{"echo"})
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 matches for 'echo' (tool+resource), got %v err=%v", all, err)
	}
	// 按类型过滤。
	onlyTools, _, err := RunSearch(entries, []string{"--tools", "REPEAT"})
	if err != nil || len(onlyTools) != 1 || onlyTools[0] != "tools/echo:echo" {
		t.Fatalf("expected tools/echo:echo, got %v err=%v", onlyTools, err)
	}
	onlySkills, _, err := RunSearch(entries, []string{"--skills", "diffs"})
	if err != nil || len(onlySkills) != 1 || onlySkills[0] != "skills/demo/SKILL.md" {
		t.Fatalf("expected skills/demo/SKILL.md, got %v err=%v", onlySkills, err)
	}
	// --help 返回帮助。
	_, help, err := RunSearch(entries, []string{"--help"})
	if err != nil || !help {
		t.Fatalf("expected help=true, got help=%v err=%v", help, err)
	}
}

func TestBuildOmitsSearchWhenAllCapabilitiesHidden(t *testing.T) {
	reg, err := capability.New(context.Background(), &fakeAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := Build(context.Background(), reg, Options{
		BinPath:     "/usr/bin/bare",
		SockPath:    "/tmp/bare.sock",
		SessionID:   "s1",
		ToolVisible: func(string) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	toolsDir := find(t, root, "tools")
	if len(toolsDir.Children) != 0 {
		t.Fatalf("expected empty tools/ when everything is hidden, got %d children", len(toolsDir.Children))
	}
}
