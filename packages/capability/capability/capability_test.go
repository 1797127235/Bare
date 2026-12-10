package capability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeAdapter struct {
	name      string
	tools     []Tool
	resources []Resource
	skills    []Skill
	invoked   []string
	result    Result
	invokeErr error
	readCount int
	readValue string
}

func (f *fakeAdapter) Name() string                                  { return f.name }
func (f *fakeAdapter) Tools(context.Context) ([]Tool, error)         { return f.tools, nil }
func (f *fakeAdapter) Resources(context.Context) ([]Resource, error) { return f.resources, nil }
func (f *fakeAdapter) Skills(context.Context) ([]Skill, error)       { return f.skills, nil }
func (f *fakeAdapter) ReadResource(_ context.Context, uri string) ([]byte, error) {
	f.readCount++
	if f.readValue != "" {
		return []byte(f.readValue), nil
	}
	return []byte("data:" + uri), nil
}
func (f *fakeAdapter) Close() error { return nil }
func (f *fakeAdapter) Invoke(_ context.Context, name string, _ json.RawMessage) (Result, error) {
	f.invoked = append(f.invoked, name)
	if f.invokeErr != nil {
		return Result{}, f.invokeErr
	}
	return f.result, nil
}

func TestRegistryPrefixesToolNamesPerServer(t *testing.T) {
	a := &fakeAdapter{name: "echo", tools: []Tool{{Name: "echo", Description: "repeat"}}}
	b := &fakeAdapter{name: "other", tools: []Tool{{Name: "echo"}}}
	reg, err := New(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	snap := reg.Snapshot()
	if len(snap.Tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(snap.Tools))
	}
	want := map[string]bool{"echo:echo": true, "other:echo": true}
	for _, tool := range snap.Tools {
		if !want[tool.Name] {
			t.Errorf("unexpected projected tool name %q", tool.Name)
		}
	}
}

func TestRegistryInvokeDispatchesOriginalName(t *testing.T) {
	a := &fakeAdapter{name: "echo", tools: []Tool{{Name: "echo"}}, result: Result{Text: "hi"}}
	reg, err := New(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	res, err := reg.Invoke(context.Background(), "echo:echo", json.RawMessage(`{"m":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hi" {
		t.Errorf("want text hi, got %q", res.Text)
	}
	if len(a.invoked) != 1 || a.invoked[0] != "echo" {
		t.Errorf("adapter should receive original name echo, got %v", a.invoked)
	}
}

func TestRegistryInvokeUnknownToolFails(t *testing.T) {
	reg, err := New(context.Background(), &fakeAdapter{name: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = reg.Invoke(context.Background(), "echo:nope", nil)
	if err == nil {
		t.Fatal("expected error for unknown tool")
	}
}

func TestRegistryProjectsResourcePaths(t *testing.T) {
	a := &fakeAdapter{name: "echo", resources: []Resource{{URI: "echo://data/greeting.txt", Name: "greeting"}}}
	reg, err := New(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	snap := reg.Snapshot()
	if len(snap.Resources) != 1 || snap.Resources[0].Path != "echo/data/greeting.txt" {
		t.Fatalf("unexpected resource projection: %+v", snap.Resources)
	}
	data, err := reg.ReadResource(context.Background(), "echo/data/greeting.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "data:echo://data/greeting.txt" {
		t.Errorf("ReadResource should dispatch original URI, got %q", data)
	}
}

func TestRegistryRejectsDuplicateAdapterNames(t *testing.T) {
	_, err := New(context.Background(), &fakeAdapter{name: "echo"}, &fakeAdapter{name: "echo"})
	if err == nil {
		t.Fatal("expected error for duplicate adapter names")
	}
}

func TestRegistryDocContainsSchemaAndUsage(t *testing.T) {
	a := &fakeAdapter{name: "echo", tools: []Tool{{
		Name: "echo", Description: "repeat a message",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}}
	reg, err := New(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	doc, ok := reg.Doc("echo:echo")
	if !ok {
		t.Fatal("Doc should find projected tool")
	}
	for _, want := range []string{"echo:echo", "repeat a message", `{"type":"object"}`, "--json"} {
		if !contains(doc, want) {
			t.Errorf("doc missing %q:\n%s", want, doc)
		}
	}
}

func TestResourceCacheHitsExpiresAndInvalidatesPerAdapter(t *testing.T) {
	a := &fakeAdapter{
		name:      "svcA",
		tools:     []Tool{{Name: "write"}},
		resources: []Resource{{URI: "svcA://doc/a.txt", Name: "a"}},
		readValue: "v1",
	}
	b := &fakeAdapter{
		name:      "svcB",
		resources: []Resource{{URI: "svcB://doc/b.txt", Name: "b"}},
		readValue: "b1",
	}
	reg, err := New(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	reg.cache.now = func() time.Time { return now }

	var invalidated []string
	reg.SetOnInvalidate(func(adapter string) { invalidated = append(invalidated, adapter) })

	// 首次读取走底层，第二次命中缓存。
	got, err := reg.ReadResource(context.Background(), "svcA/doc/a.txt")
	if err != nil || string(got) != "v1" {
		t.Fatalf("first read: %q %v", got, err)
	}
	got[0] = 'X' // 修改返回切片不应污染缓存
	got2, err := reg.ReadResource(context.Background(), "svcA/doc/a.txt")
	if err != nil || string(got2) != "v1" || a.readCount != 1 {
		t.Fatalf("second read should hit cache cleanly: got=%q count=%d err=%v", got2, a.readCount, err)
	}

	// 读取 svcB 也进入缓存。
	if _, err := reg.ReadResource(context.Background(), "svcB/doc/b.txt"); err != nil {
		t.Fatal(err)
	}
	if b.readCount != 1 {
		t.Fatalf("svcB readCount want 1, got %d", b.readCount)
	}

	// 调用 svcA 的工具后，svcA 的资料缓存被清空，但 svcB 仍命中缓存。
	a.readValue = "v2"
	if _, err := reg.Invoke(context.Background(), "svcA:write", nil); err != nil {
		t.Fatal(err)
	}
	if len(invalidated) != 1 || invalidated[0] != "svcA" {
		t.Fatalf("expected onInvalidate(svcA), got %v", invalidated)
	}
	got3, err := reg.ReadResource(context.Background(), "svcA/doc/a.txt")
	if err != nil || string(got3) != "v2" || a.readCount != 2 {
		t.Fatalf("after tool invoke svcA should refresh: got=%q count=%d err=%v", got3, a.readCount, err)
	}
	if _, err := reg.ReadResource(context.Background(), "svcB/doc/b.txt"); err != nil || b.readCount != 1 {
		t.Fatalf("svcB cache should remain intact, readCount=%d", b.readCount)
	}

	// 工具报错时也必须清缓存（远程状态可能已被修改）。
	a.readValue = "v3"
	a.invokeErr = errors.New("boom")
	_, _ = reg.Invoke(context.Background(), "svcA:write", nil)
	got4, err := reg.ReadResource(context.Background(), "svcA/doc/a.txt")
	if err != nil || string(got4) != "v3" || a.readCount != 3 {
		t.Fatalf("failed tool invoke must still invalidate cache: got=%q count=%d", got4, a.readCount)
	}

	// 超过 TTL（30s）后自动过期重新读取。
	a.readValue = "v4"
	now = now.Add(DefaultResourceCacheTTL + time.Second)
	got5, err := reg.ReadResource(context.Background(), "svcA/doc/a.txt")
	if err != nil || string(got5) != "v4" || a.readCount != 4 {
		t.Fatalf("expired entry should re-fetch: got=%q count=%d", got5, a.readCount)
	}
}

func TestResourceCacheEvictsOldestOverEntryLimit(t *testing.T) {
	c := newResourceCache(DefaultResourceCacheTTL)
	for i := 0; i < maxCacheEntriesPerAdapter+5; i++ {
		c.put("svc", fmt.Sprintf("svc/r/%d", i), []byte("x"))
	}
	if _, hit := c.get("svc", "svc/r/0"); hit {
		t.Fatal("oldest entry should have been evicted")
	}
	if _, hit := c.get("svc", fmt.Sprintf("svc/r/%d", maxCacheEntriesPerAdapter+4)); !hit {
		t.Fatal("newest entry should remain cached")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
