package snapshots

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runIn runs a command in dir and returns its combined output.
func runIn(dir string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestUndoRestoresTheLastTurn(t *testing.T) {
	work := t.TempDir()
	sess := t.TempDir()
	store := t.TempDir()
	orig := filepath.Join(work, "a.txt")
	if err := os.WriteFile(orig, []byte("before\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s := New(sess, work, store)
	if s.Disabled() != "" {
		t.Fatalf("undo must be available: %s", s.Disabled())
	}
	commit, err := s.Checkpoint("turn one")
	if err != nil {
		t.Fatal(err)
	}
	// what the turn did: edit a file, add a file, delete nothing
	if err := os.WriteFile(orig, []byte("after\n"), 0644); err != nil {
		t.Fatal(err)
	}
	added := filepath.Join(work, "b.txt")
	if err := os.WriteFile(added, []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s.Finish(commit)

	entry, changes, err := s.Undo()
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || entry.Label != "turn one" {
		t.Fatalf("undo must report the checkpoint it took back: %+v", entry)
	}
	if len(changes) != 2 {
		t.Fatalf("expected 2 changes, got %+v", changes)
	}
	data, err := os.ReadFile(orig)
	if err != nil || string(data) != "before\n" {
		t.Fatalf("edited file must be restored, got %q (%v)", data, err)
	}
	if _, err := os.Stat(added); !os.IsNotExist(err) {
		t.Fatalf("file added by the turn must be removed, stat err = %v", err)
	}
	if len(s.Entries()) != 0 {
		t.Fatalf("undone checkpoint must be dropped: %+v", s.Entries())
	}
	if _, _, err := s.Undo(); err == nil || !strings.Contains(err.Error(), "nothing to undo") {
		t.Fatalf("a second undo must say there is nothing left, got %v", err)
	}
}

// A file deleted by a turn comes back; a file the turn only touched in the
// checkpoint is not reported as a change.
func TestUndoRestoresDeletedFile(t *testing.T) {
	work := t.TempDir()
	s := New(t.TempDir(), work, t.TempDir())
	gone := filepath.Join(work, "gone.txt")
	if err := os.WriteFile(gone, []byte("keep me\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Checkpoint("turn"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Undo(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(gone)
	if err != nil || string(data) != "keep me\n" {
		t.Fatalf("deleted file must come back, got %q (%v)", data, err)
	}
}

// The project's own repository is never written to: the checkpoint lives in
// the private store and the project keeps a clean status.
func TestProjectRepositoryIsLeftAlone(t *testing.T) {
	work := t.TempDir()
	store := t.TempDir()
	if out, err := runIn(work, "git", "init", "-q"); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work, "tracked.txt"), []byte("v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := runIn(work, "git", "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runIn(work, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), work, store)
	if _, err := s.Checkpoint("turn"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "tracked.txt"), []byte("v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Undo(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(work, "tracked.txt"))
	if string(data) != "v1\n" {
		t.Fatalf("undo must restore the file, got %q", data)
	}
	// the project repo must not know about the snapshot commits
	out, err := runIn(work, "git", "log", "--oneline")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(out), "\n") != 0 {
		t.Fatalf("project history must stay at one commit, got:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(work, ".git", "bare.lock")); err == nil {
		t.Fatal("the private lock file must not live in the project repository")
	}
}
