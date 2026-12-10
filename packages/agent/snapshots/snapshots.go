// Package snapshots takes per-turn checkpoints of the working directory so a
// turn can be undone. It follows FreeHand's snapshots.py: every folder worked
// in gets one private git repository (outside the project), its work tree is
// the folder, and before a turn the current files are committed there. Undo
// compares that checkpoint with the files now and restores what changed.
//
// Nothing is ever written to the project's own repository, index or branches.
// In a git repository the private store borrows the project's objects
// (objects/info/alternates), so committed files are not stored twice.
package snapshots

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Timeout bounds one git call; a snapshot of a huge tree must not hang a turn.
const Timeout = 30 * time.Second

// MaxFileBytes: files larger than this are left out for good. Data, media and
// archives are rarely what a turn edits, and copying them costs seconds and
// hundreds of megabytes per session.
const MaxFileBytes = 1024 * 1024

// alwaysLeftOut is written into the private repository's info/exclude. The
// project's own .gitignore is honoured as well (git reads it from the work
// tree), and .git/ is excluded so the project's repository never enters a
// snapshot.
var alwaysLeftOut = []string{
	"node_modules/", ".venv/", "venv/", "__pycache__/", "*.pyc", ".mypy_cache/",
	".pytest_cache/", ".ruff_cache/", ".tox/", ".DS_Store", ".git/",
}

// Change is one file that differs between a checkpoint and the files now.
type Change struct {
	Status string `json:"status"` // A added, M modified, D deleted since the checkpoint
	Path   string `json:"path"`
}

// Entry is one turn's checkpoint.
type Entry struct {
	Commit string  `json:"commit"`
	Label  string  `json:"label"`
	Time   float64 `json:"time"`
	End    string  `json:"end,omitempty"`
}

// Snapshots is one session's view of a folder's shared private repository.
type Snapshots struct {
	mu       sync.Mutex
	gitDir   string
	index    string
	workdir  string
	disabled string
	leftOut  int
}

// New opens (and creates on first use) the private repository for workdir.
// storeRoot is where private repositories live (Bare's data dir).
func New(sessionDir, workdir, storeRoot string) *Snapshots {
	abs, err := filepath.Abs(workdir)
	if err != nil {
		abs = workdir
	}
	key := sha256.Sum256([]byte(abs))
	name := filepath.Base(abs)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "root"
	}
	s := &Snapshots{
		gitDir:  filepath.Join(storeRoot, "snapshots", name+"-"+hex.EncodeToString(key[:])[:16]),
		index:   filepath.Join(sessionDir, "snapshots.json"),
		workdir: abs,
	}
	if home, err := os.UserHomeDir(); err == nil && abs == filepath.Clean(home) {
		s.disabled = "undo is off when working directly in " + abs
	}
	if abs == string(filepath.Separator) {
		s.disabled = "undo is off when working in /"
	}
	return s
}

// Disabled reports why undo is unavailable ("" when it works).
func (s *Snapshots) Disabled() string { return s.disabled }

func gitEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (s *Snapshots) git(args ...string) (string, error) {
	base := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.quotePath=false",
		"-c", "user.name=bare",
		"-c", "user.email=bare@localhost",
		"-c", "commit.gpgsign=false",
		"--git-dir=" + s.gitDir,
		"--work-tree=" + s.workdir,
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = s.workdir
	cmd.Env = gitEnv()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("git is not installed")
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return "", errors.New(msg)
	}
	return string(out), nil
}

// lock serialises git calls across threads and processes (another session may
// work in the same folder at the same time).
func (s *Snapshots) lock() (func(), error) {
	if err := os.MkdirAll(s.gitDir, 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.gitDir, "bare.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func (s *Snapshots) ensureRepo() error {
	if _, err := os.Stat(filepath.Join(s.gitDir, "HEAD")); err == nil {
		return nil
	}
	if _, err := s.git("init", "-q"); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.gitDir, "info"), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.gitDir, "info", "exclude"),
		[]byte(strings.Join(alwaysLeftOut, "\n")+"\n"), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.gitDir, "workdir"), []byte(s.workdir+"\n"), 0644); err != nil {
		return err
	}
	s.borrowObjects()
	return nil
}

// borrowObjects points the private store at the project's object store, so
// files the project already committed are not stored again. Read-only: the
// project's repository is never written to.
func (s *Snapshots) borrowObjects() {
	cmd := exec.Command("git", "-c", "core.fsmonitor=false", "rev-parse", "--git-common-dir")
	cmd.Dir = s.workdir
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return
	}
	objects := filepath.Join(s.workdir, common, "objects")
	if fi, err := os.Stat(objects); err != nil || !fi.IsDir() {
		return
	}
	if filepath.Clean(objects) == filepath.Clean(filepath.Join(s.gitDir, "objects")) {
		return
	}
	if err := os.MkdirAll(filepath.Join(s.gitDir, "objects", "info"), 0755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(s.gitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0644)
}

// literal turns a path into a gitignore pattern that matches only itself.
func literal(path string) string {
	var b strings.Builder
	for _, r := range path {
		if strings.ContainsRune("*?[]\\!#", r) {
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	out := b.String()
	if strings.HasSuffix(out, " ") {
		out = out[:len(out)-1] + "\\ "
	}
	return out
}

// prepare excludes what must never enter a snapshot and returns the pathspec
// exclusions for nested repositories that have no commit yet (git cannot
// record those as gitlinks and `add -A` would fail on them).
func (s *Snapshots) prepare() []string {
	out, err := s.git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil
	}
	var big []string
	var unborn []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			if !s.hasCommit(filepath.Join(s.workdir, p)) {
				unborn = append(unborn, strings.TrimSuffix(p, "/"))
			}
			continue
		}
		if fi, err := os.Stat(filepath.Join(s.workdir, p)); err == nil && fi.Size() > MaxFileBytes {
			big = append(big, p)
		}
	}
	if len(big) > 0 {
		f, err := os.OpenFile(filepath.Join(s.gitDir, "info", "exclude"), os.O_APPEND|os.O_WRONLY, 0644)
		if err == nil {
			for _, p := range big {
				fmt.Fprintf(f, "/%s\n", literal(p))
			}
			f.Close()
		}
		s.leftOut += len(big)
	}
	return unborn
}

func (s *Snapshots) hasCommit(dir string) bool {
	cmd := exec.Command("git", "-c", "core.fsmonitor=false", "rev-parse", "--verify", "-q", "HEAD")
	cmd.Dir = dir
	cmd.Env = gitEnv()
	return cmd.Run() == nil
}

func (s *Snapshots) commit(message string) (string, error) {
	if err := s.ensureRepo(); err != nil {
		return "", err
	}
	unborn := s.prepare()
	args := []string{"add", "-A", "--", "."}
	for _, p := range unborn {
		args = append(args, ":(exclude,literal)"+p)
	}
	if _, err := s.git(args...); err != nil {
		return "", err
	}
	if _, err := s.git("commit", "-q", "--allow-empty", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	head, err := s.git("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(head), nil
}

// Checkpoint records the files as they are before a turn. It returns the
// commit, or an error; a failure disables undo for the session.
func (s *Snapshots) Checkpoint(label string) (string, error) {
	if s.disabled != "" {
		return "", errors.New(s.disabled)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if len(label) > 200 {
		label = label[:200]
	}
	commit, err := s.commit("before: " + label)
	if err != nil {
		s.disabled = "undo is off for this session: " + err.Error()
		return "", err
	}
	entries := s.entries()
	entries = append(entries, Entry{Commit: commit, Label: label, Time: float64(time.Now().Unix())})
	if err := s.save(entries); err != nil {
		return "", err
	}
	return commit, nil
}

// Finish records where the turn ended, so undo knows which edits were its own.
func (s *Snapshots) Finish(commit string) {
	if commit == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return
	}
	defer unlock()
	end, err := s.commit("end of turn")
	if err != nil {
		return
	}
	entries := s.entries()
	for i := range entries {
		if entries[i].Commit == commit {
			entries[i].End = end
		}
	}
	_ = s.save(entries)
}

// Entries lists this session's checkpoints, oldest first.
func (s *Snapshots) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries()
}

func (s *Snapshots) entries() []Entry {
	data, err := os.ReadFile(s.index)
	if err != nil {
		return nil
	}
	var out []Entry
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

func (s *Snapshots) save(entries []Entry) error {
	if err := os.MkdirAll(filepath.Dir(s.index), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entries, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.index, append(data, '\n'), 0644)
}

// ChangesSince lists every file that differs between commit and the files now.
func (s *Snapshots) ChangesSince(commit string) ([]Change, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.changesSince(commit)
}

func (s *Snapshots) changesSince(commit string) ([]Change, error) {
	now, err := s.commit("now")
	if err != nil {
		return nil, err
	}
	out, err := s.git("diff", "--name-status", "--no-renames", "-z", commit, now)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(out, "\x00")
	var changes []Change
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "" || parts[i+1] == "" {
			continue
		}
		changes = append(changes, Change{Status: parts[i], Path: parts[i+1]})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

// Undo takes back the last turn's edits and drops its checkpoint. It returns
// the checkpoint and what it changed.
func (s *Snapshots) Undo() (*Entry, []Change, error) {
	if s.disabled != "" {
		return nil, nil, errors.New(s.disabled)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	entries := s.entries()
	if len(entries) == 0 {
		return nil, nil, errors.New("nothing to undo")
	}
	last := entries[len(entries)-1]
	changes, err := s.changesSince(last.Commit)
	if err != nil {
		return nil, nil, err
	}
	if err := s.restore(last.Commit, changes); err != nil {
		return nil, nil, err
	}
	if err := s.save(entries[:len(entries)-1]); err != nil {
		return nil, nil, err
	}
	return &last, changes, nil
}

// restore puts every file back as it was at commit: files added since are
// removed, the rest are checked out from the checkpoint.
func (s *Snapshots) restore(commit string, changes []Change) error {
	var toCheckout []string
	for _, c := range changes {
		if c.Status == "A" {
			s.remove(c.Path)
			continue
		}
		toCheckout = append(toCheckout, c.Path)
	}
	for i := 0; i < len(toCheckout); i += 200 {
		end := i + 200
		if end > len(toCheckout) {
			end = len(toCheckout)
		}
		args := append([]string{"checkout", commit, "--"}, toCheckout[i:end]...)
		if _, err := s.git(args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Snapshots) remove(path string) {
	target := filepath.Join(s.workdir, path)
	fi, err := os.Lstat(target)
	if err != nil {
		return
	}
	if fi.IsDir() {
		_ = os.RemoveAll(target)
	} else {
		_ = os.Remove(target)
	}
	parent := filepath.Dir(target)
	for parent != s.workdir && parent != string(filepath.Separator) {
		if entries, err := os.ReadDir(parent); err != nil || len(entries) > 0 {
			break
		}
		if os.Remove(parent) != nil {
			break
		}
		parent = filepath.Dir(parent)
	}
}

// FormatChanges renders changes for a terminal.
func FormatChanges(changes []Change) string {
	if len(changes) == 0 {
		return "(no file changes)"
	}
	var b strings.Builder
	for _, c := range changes {
		fmt.Fprintf(&b, "%s\t%s\n", c.Status, c.Path)
	}
	return b.String()
}

// FormatEntries renders the checkpoint list for a terminal.
func FormatEntries(entries []Entry) string {
	if len(entries) == 0 {
		return "(no checkpoints yet)"
	}
	var b strings.Builder
	for i, e := range entries {
		fmt.Fprintf(&b, "%d\t%s\t%s\n", i+1, time.Unix(int64(e.Time), 0).Format("15:04:05"), e.Label)
	}
	return b.String()
}

// LeftOut counts the files excluded for being too large.
func (s *Snapshots) LeftOut() int { return s.leftOut }

// FileChange is one file a turn touched, with its patch when requested.
type FileChange struct {
	Status    string `json:"status"`
	Path      string `json:"path"`
	Patch     string `json:"patch,omitempty"`
	Additions int    `json:"additions,omitempty"`
	Deletions int    `json:"deletions,omitempty"`
	Conflict  bool   `json:"conflict,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// TurnChanges is the file set between a checkpoint's start and end commits.
type TurnChanges struct {
	Entry Entry        `json:"entry"`
	Files []FileChange `json:"files"`
}

// RewindPreview says what taking the last turn back would do now. A file the
// person changed on the same lines is marked Conflict; other files still carry
// their own edits when the reverse patch applies cleanly.
type RewindPreview struct {
	Entry    Entry        `json:"entry"`
	Files    []FileChange `json:"files"`
	CanForce bool         `json:"canForce"`
}

// RewindResult is what actually changed.
type RewindResult struct {
	Entry  Entry        `json:"entry"`
	Files  []FileChange `json:"files"`
	Backup string       `json:"backup,omitempty"`
	Forced bool         `json:"forced,omitempty"`
}

type rewindRecord struct {
	Entry  Entry    `json:"entry"`
	Backup string   `json:"backup"`
	Files  []string `json:"files"`
}

func (s *Snapshots) rewindPath() string { return filepath.Join(filepath.Dir(s.index), "rewind.json") }

func (s *Snapshots) gitInput(input string, args ...string) (string, error) {
	base := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.quotePath=false",
		"-c", "user.name=bare",
		"-c", "user.email=bare@localhost",
		"-c", "commit.gpgsign=false",
		"--git-dir=" + s.gitDir,
		"--work-tree=" + s.workdir,
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = s.workdir
	cmd.Env = gitEnv()
	cmd.Stdin = strings.NewReader(input)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return "", errors.New(msg)
	}
	return string(out), nil
}

func countPatch(patch string) (add, del int) {
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
		case strings.HasPrefix(line, "+"):
			add++
		case strings.HasPrefix(line, "-"):
			del++
		}
	}
	return
}

func (s *Snapshots) changesBetween(start, end string) ([]FileChange, error) {
	if start == "" || end == "" {
		return nil, errors.New("turn has no start and end checkpoint")
	}
	out, err := s.git("diff", "--name-status", "--no-renames", "-z", start, end)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(out, "\x00")
	var files []FileChange
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "" || parts[i+1] == "" {
			continue
		}
		files = append(files, FileChange{Status: parts[i], Path: parts[i+1]})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func (s *Snapshots) patchFor(start, end, path string) (string, error) {
	return s.git("diff", "--no-color", "--no-ext-diff", "--binary", start, end, "--", path)
}

// LastTurnChanges lists the files the last completed turn touched. It does not
// look at changes made after that turn.
func (s *Snapshots) LastTurnChanges() (*TurnChanges, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].End == "" {
			continue
		}
		unlock, err := s.lock()
		if err != nil {
			return nil, err
		}
		defer unlock()
		files, err := s.changesBetween(entries[i].Commit, entries[i].End)
		if err != nil {
			return nil, err
		}
		for j := range files {
			patch, err := s.patchFor(entries[i].Commit, entries[i].End, files[j].Path)
			if err != nil {
				continue
			}
			files[j].Patch = patch
			files[j].Additions, files[j].Deletions = countPatch(patch)
		}
		return &TurnChanges{Entry: entries[i], Files: files}, nil
	}
	return nil, errors.New("no completed turn")
}

// RewindPreview checks whether the last turn can be reversed without
// overwriting edits made after it.
func (s *Snapshots) RewindPreview() (*RewindPreview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.entries()
	var last *Entry
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].End != "" {
			last = &entries[i]
			break
		}
	}
	if last == nil {
		return nil, errors.New("no completed turn to undo")
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	files, err := s.changesBetween(last.Commit, last.End)
	if err != nil {
		return nil, err
	}
	preview := &RewindPreview{Entry: *last}
	for i := range files {
		patch, err := s.patchFor(last.Commit, last.End, files[i].Path)
		if err != nil {
			files[i].Conflict, files[i].Reason = true, err.Error()
			preview.CanForce = true
			preview.Files = append(preview.Files, files[i])
			continue
		}
		files[i].Patch = patch
		files[i].Additions, files[i].Deletions = countPatch(patch)
		if _, err := s.gitInput(patch, "apply", "--check", "-R", "--whitespace=nowarn", "-"); err != nil {
			files[i].Conflict, files[i].Reason = true, err.Error()
			preview.CanForce = true
		}
		preview.Files = append(preview.Files, files[i])
	}
	return preview, nil
}

// Rewind reverses only the lines the last turn changed. Files that can be
// reversed cleanly keep edits made after the turn; conflicting files are
// skipped unless force is set, in which case their turn changes are restored
// wholesale and a backup is written so PutBack can return the person's work.
func (s *Snapshots) Rewind(force bool) (*RewindResult, error) {
	preview, err := s.RewindPreview()
	if err != nil {
		return nil, err
	}
	var conflicts []string
	for _, f := range preview.Files {
		if f.Conflict {
			conflicts = append(conflicts, f.Path)
		}
	}
	if len(conflicts) > 0 && !force {
		return nil, fmt.Errorf("these files changed after the turn: %s", strings.Join(conflicts, ", "))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	backup, err := s.commit("before rewind")
	if err != nil {
		return nil, err
	}
	var clean strings.Builder
	var paths []string
	for _, f := range preview.Files {
		paths = append(paths, f.Path)
		if !f.Conflict {
			clean.WriteString(f.Patch)
		}
	}
	if clean.Len() > 0 {
		if _, err := s.gitInput(clean.String(), "apply", "-R", "--whitespace=nowarn", "-"); err != nil {
			return nil, fmt.Errorf("rewind failed: %w", err)
		}
	}
	if force {
		for _, f := range preview.Files {
			if !f.Conflict {
				continue
			}
			if f.Status == "A" {
				s.remove(f.Path)
				continue
			}
			if _, err := s.git("checkout", preview.Entry.Commit, "--", f.Path); err != nil {
				return nil, fmt.Errorf("restore %s: %w", f.Path, err)
			}
		}
	}
	rec := rewindRecord{Entry: preview.Entry, Backup: backup, Files: paths}
	data, _ := json.MarshalIndent(rec, "", " ")
	_ = os.WriteFile(s.rewindPath(), append(data, '\n'), 0644)
	entries := s.entries()
	if len(entries) > 0 {
		entries = entries[:len(entries)-1]
		_ = s.save(entries)
	}
	return &RewindResult{Entry: preview.Entry, Files: preview.Files, Backup: backup, Forced: force}, nil
}

// PutBack restores the files a forced rewind overwrote, undoing the rewind.
func (s *Snapshots) PutBack() error {
	data, err := os.ReadFile(s.rewindPath())
	if err != nil {
		return errors.New("nothing to put back")
	}
	var rec rewindRecord
	if json.Unmarshal(data, &rec) != nil || rec.Backup == "" {
		return errors.New("nothing to put back")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	for _, p := range rec.Files {
		if _, err := s.git("checkout", rec.Backup, "--", p); err != nil {
			return err
		}
	}
	entries := s.entries()
	entries = append(entries, rec.Entry)
	if err := s.save(entries); err != nil {
		return err
	}
	return os.Remove(s.rewindPath())
}

// MoveCheckpoint returns the last completed turn without changing files.
func (s *Snapshots) MoveCheckpoint() (*Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].End != "" {
			return &entries[i], nil
		}
	}
	return nil, errors.New("no completed turn")
}
