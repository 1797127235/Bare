package contextguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validDoc = `<!-- bare:context v1 session=test -->
<!-- bare:turn id=0 role=system -->
init

<!-- bare:turn id=1 role=user -->
hello

<!-- bare:turn id=2 role=assistant -->
hi
`

func setup(t *testing.T) (*Guard, string) {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "snapshots"), 0755)
	os.WriteFile(filepath.Join(dir, "transcript.md"), []byte(validDoc), 0644)
	g, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return g, dir
}

func TestValidateAcceptsWellFormedAndPruned(t *testing.T) {
	if err := Validate([]byte(validDoc)); err != nil {
		t.Fatalf("valid doc rejected: %v", err)
	}
	pruned := `<!-- bare:context v1 session=test -->
<!-- bare:turn id=2 role=assistant -->
hi
`
	if err := Validate([]byte(pruned)); err != nil {
		t.Fatalf("pruning whole turns should be allowed: %v", err)
	}
}

func TestValidateRejectsBrokenDocs(t *testing.T) {
	cases := map[string]string{
		"empty":          "",
		"no header":      "<!-- bare:turn id=1 role=user -->\nhello\n",
		"damaged marker": validDoc + "\n<!-- bare:turn id=3 role=bogus -->\n",
		"decreasing ids": "<!-- bare:context v1 session=test -->\n<!-- bare:turn id=5 role=user -->\nx\n<!-- bare:turn id=2 role=assistant -->\ny\n",
	}
	for name, doc := range cases {
		if err := Validate([]byte(doc)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestValidateAcceptsAgentStyleSameTurnId(t *testing.T) {
	// The agent appends user + assistant under one turn id; that must be valid.
	doc := `<!-- bare:context v1 session=test -->
<!-- bare:turn id=1 role=user -->
hello

<!-- bare:turn id=1 role=assistant -->
hi
`
	if err := Validate([]byte(doc)); err != nil {
		t.Fatalf("same-id user+assistant must be accepted: %v", err)
	}
}

func TestValidateRejectsDuplicateAndOutOfOrderRoles(t *testing.T) {
	cases := map[string]string{
		"duplicate role": `<!-- bare:context v1 session=test -->
<!-- bare:turn id=1 role=user -->
a
<!-- bare:turn id=1 role=user -->
b
`,
		"user after assistant": `<!-- bare:context v1 session=test -->
<!-- bare:turn id=1 role=assistant -->
a
<!-- bare:turn id=1 role=user -->
b
`,
	}
	for name, doc := range cases {
		if err := Validate([]byte(doc)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestCommitSnapshotsValidEdit(t *testing.T) {
	g, dir := setup(t)
	edited := validDoc + "\n<!-- bare:turn id=3 role=user -->\nmore\n"
	if err := g.Commit([]byte(edited)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "snapshots", "v0002.md")); err != nil {
		t.Error("valid edit should create v0002 (v0001 is the baseline)")
	}
	data, _ := os.ReadFile(filepath.Join(dir, "transcript.md"))
	if string(data) != edited {
		t.Error("transcript should hold the committed content")
	}
	if st := g.Stats(); st.Snapshots != 2 || st.PrefixBreaks != 0 || st.LastWrite != "ok" {
		t.Errorf("pure append should not break prefix: %+v", st)
	}
}

func TestCommitRejectsInvalidAndKeepsOriginal(t *testing.T) {
	g, dir := setup(t)
	if err := g.Commit(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty commit must be rejected: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "transcript.md"))
	if string(data) != validDoc {
		t.Error("rejected write must leave original untouched")
	}
	le, _ := os.ReadFile(filepath.Join(dir, "last_error"))
	if !strings.Contains(string(le), "empty truncation") {
		t.Errorf("last_error should explain rejection: %q", le)
	}
	if _, err := os.Stat(filepath.Join(dir, "snapshots", "v0002.md")); !os.IsNotExist(err) {
		t.Error("rejected write must not snapshot")
	}
}

func TestCommitCountsPrefixBreaks(t *testing.T) {
	g, _ := setup(t)
	edited := strings.Replace(validDoc, "hello", "HELLO", 1)
	if err := g.Commit([]byte(edited)); err != nil {
		t.Fatal(err)
	}
	if st := g.Stats(); st.PrefixBreaks != 1 {
		t.Errorf("history edit should break prefix once: %+v", st)
	}
}

func TestCheckBoundaryRestoresCorruptedFile(t *testing.T) {
	g, dir := setup(t)
	os.WriteFile(filepath.Join(dir, "transcript.md"), []byte("garbage"), 0644)
	if err := g.CheckBoundary(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("boundary should detect corruption: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "transcript.md"))
	if string(data) != validDoc {
		t.Error("boundary should restore the latest snapshot")
	}
	le, _ := os.ReadFile(filepath.Join(dir, "last_error"))
	if !strings.Contains(string(le), "restored last snapshot") {
		t.Errorf("last_error should mention restore: %q", le)
	}
}
