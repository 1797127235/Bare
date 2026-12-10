package skill

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestScannerFindsOnlySkillDirs(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"demo", "not-a-skill", "empty"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, "demo", "SKILL.md"), []byte("# demo"), 0644)
	os.WriteFile(filepath.Join(root, "not-a-skill", "README.md"), []byte("x"), 0644)

	a := New([]string{root})
	skills, err := a.Skills(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "demo" {
		t.Fatalf("want only demo skill, got %+v", skills)
	}
	if skills[0].Dir != filepath.Join(root, "demo") {
		t.Errorf("skill dir: got %q", skills[0].Dir)
	}
}

func TestScannerFirstRootWinsOnNameCollision(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	for _, root := range []string{r1, r2} {
		os.MkdirAll(filepath.Join(root, "demo"), 0755)
		os.WriteFile(filepath.Join(root, "demo", "SKILL.md"), []byte(root), 0644)
	}
	a := New([]string{r1, r2})
	skills, _ := a.Skills(context.Background())
	if len(skills) != 1 || skills[0].Dir != filepath.Join(r1, "demo") {
		t.Fatalf("first root should win, got %+v", skills)
	}
}

func TestScannerMissingDirsAreIgnored(t *testing.T) {
	a := New([]string{filepath.Join(t.TempDir(), "does-not-exist")})
	skills, err := a.Skills(context.Background())
	if err != nil || len(skills) != 0 {
		t.Fatalf("missing dirs should be ignored, got %v %v", skills, err)
	}
}

func TestScannerIsReadOnly(t *testing.T) {
	a := New(nil)
	if _, err := a.Invoke(context.Background(), "demo", nil); err == nil {
		t.Fatal("skills are read-only; invoke must fail")
	}
	tools, err := a.Tools(context.Background())
	if err != nil || len(tools) != 0 {
		t.Fatalf("skill adapter exposes no tools, got %v %v", tools, err)
	}
}
