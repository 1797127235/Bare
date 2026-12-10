package runtime

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestSessionMetaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := SessionMeta{
		ID: "s-1", Cwd: "/tmp/project", Model: "compat/model",
		ModelDetail: "compat/model", Title: "fix the failing test",
		CreatedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC),
	}
	if err := saveSessionMeta(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSessionMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Cwd != want.Cwd || got.Title != want.Title || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestLoadSessionMetaMissingFile(t *testing.T) {
	if _, err := LoadSessionMeta(t.TempDir()); !os.IsNotExist(err) {
		t.Fatalf("want not-exist error, got %v", err)
	}
}

func TestTitleOf(t *testing.T) {
	if got := titleOf("  fix\n the\ttest  "); got != "fix the test" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("界", 80)
	got := titleOf(long)
	if n := len([]rune(got)); n != 64 {
		t.Fatalf("truncated title has %d runes, want 64", n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated title %q has no ellipsis", got)
	}
}
