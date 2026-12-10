// Package contextguard implements transactional protection for the
// model-editable transcript (design §4.3): structural validation before
// commit, immutable snapshots per valid edit, prompt-cache prefix awareness,
// and turn-boundary degradation for the dirfs backend.
package contextguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// ErrInvalid marks a rejected write (FUSE maps it to EINVAL).
var ErrInvalid = errors.New("invalid transcript")

var (
	headerRe = regexp.MustCompile(`^<!-- bare:context v1 session=[^ ]+ -->$`)
	turnRe   = regexp.MustCompile(`^<!-- bare:turn id=(\d+) role=(user|assistant|system) -->$`)
)

// Stats is projected into the live meter.
type Stats struct {
	Snapshots    int    `json:"snapshots"`
	PrefixBreaks int    `json:"prefix_breaks"`
	LastWrite    string `json:"last_write"` // ok | rejected
}

// Guard protects one context directory (transcript.md, last_error, snapshots/).
type Guard struct {
	dir          string
	mu           sync.Mutex
	seq          int
	prefixBreaks int
	lastWrite    string
	meter        func(Stats)
	snapHook     func(version int, path string, prefixBreak bool)
}

// New opens a guard over dir and snapshots the initial transcript as the
// rollback baseline (v0001) when no snapshots exist yet.
func New(dir string) (*Guard, error) {
	g := &Guard{dir: dir}
	entries, _ := os.ReadDir(filepath.Join(dir, "snapshots"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "v") && strings.HasSuffix(e.Name(), ".md") {
			g.seq++
		}
	}
	if g.seq == 0 {
		if data, err := os.ReadFile(g.transcriptPath()); err == nil {
			if err := g.writeSnapshot(data, false); err != nil {
				return nil, err
			}
		}
	}
	return g, nil
}

// SetMeter installs the live-meter projection callback.
func (g *Guard) SetMeter(fn func(Stats)) {
	g.mu.Lock()
	g.meter = fn
	g.mu.Unlock()
}

// SetSnapshotHook installs the persistence index callback.
func (g *Guard) SetSnapshotHook(fn func(version int, path string, prefixBreak bool)) {
	g.mu.Lock()
	g.snapHook = fn
	g.mu.Unlock()
}

func (g *Guard) transcriptPath() string { return filepath.Join(g.dir, "transcript.md") }

// Validate checks the transcript structure: non-empty, intact session header,
// well-formed and non-decreasing turn markers (at most one marker per role
// within a turn id). Pruning whole turns is allowed.
func Validate(data []byte) error {
	if strings.TrimSpace(string(data)) == "" {
		return fmt.Errorf("%w: empty truncation", ErrInvalid)
	}
	lines := strings.Split(string(data), "\n")
	first := ""
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			first = strings.TrimSpace(l)
			break
		}
	}
	if !headerRe.MatchString(first) {
		return fmt.Errorf("%w: session header missing or damaged", ErrInvalid)
	}
	lastID := -1
	roles := map[string]bool{} // roles already used by the current turn id
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "<!-- bare:turn") {
			continue
		}
		m := turnRe.FindStringSubmatch(t)
		if m == nil {
			return fmt.Errorf("%w: damaged turn marker: %s", ErrInvalid, t)
		}
		id, _ := strconv.Atoi(m[1])
		role := m[2]
		if id < lastID {
			return fmt.Errorf("%w: turn ids decreasing (id=%d after %d)", ErrInvalid, id, lastID)
		}
		if id > lastID {
			lastID = id
			roles = map[string]bool{}
		}
		// One turn id carries at most one marker per role: the agent appends
		// user + assistant under the same id (agent.appendTranscript), so a
		// strict "ids must increase" rule rejected the agent's own writes.
		if roles[role] {
			return fmt.Errorf("%w: duplicate %s marker for turn id=%d", ErrInvalid, role, id)
		}
		if role == "user" && roles["assistant"] {
			return fmt.Errorf("%w: user marker after assistant in turn id=%d", ErrInvalid, id)
		}
		roles[role] = true
	}
	return nil
}

// Commit validates, snapshots and atomically applies a transcript write.
// Invalid writes leave the original untouched and record context/last_error.
func (g *Guard) Commit(data []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := Validate(data); err != nil {
		g.lastWrite = "rejected"
		g.writeLastError(err.Error())
		g.notify()
		return err
	}
	old, _ := os.ReadFile(g.transcriptPath())
	broke := len(old) > 0 && !strings.HasPrefix(string(data), string(old))
	if broke {
		g.prefixBreaks++ // edit touched history: prompt cache prefix lost
	}
	if err := g.writeSnapshot(data, broke); err != nil {
		return err
	}
	if err := writeAtomic(g.transcriptPath(), data); err != nil {
		return err
	}
	g.lastWrite = "ok"
	g.writeLastError("")
	g.notify()
	return nil
}

// CheckBoundary is the dirfs degradation: validate at turn boundary and
// restore the latest snapshot when the model corrupted the file directly.
func (g *Guard) CheckBoundary() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	data, err := os.ReadFile(g.transcriptPath())
	if err != nil {
		return nil
	}
	if verr := Validate(data); verr != nil {
		if snap := g.latestSnapshot(); snap != nil {
			_ = writeAtomic(g.transcriptPath(), snap)
			g.lastWrite = "rejected"
			g.writeLastError("invalid edit detected at turn boundary; restored last snapshot: " + verr.Error())
			g.notify()
		}
		return verr
	}
	return nil
}

// Stats returns a copy of the current counters.
func (g *Guard) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	return Stats{Snapshots: g.seq, PrefixBreaks: g.prefixBreaks, LastWrite: g.lastWrite}
}

func (g *Guard) writeSnapshot(data []byte, prefixBreak bool) error {
	dir := filepath.Join(g.dir, "snapshots")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	g.seq++
	name := filepath.Join(dir, fmt.Sprintf("v%04d.md", g.seq))
	if err := os.WriteFile(name, data, 0444); err != nil {
		return err
	}
	if g.snapHook != nil {
		g.snapHook(g.seq, name, prefixBreak)
	}
	return nil
}

func (g *Guard) latestSnapshot() []byte {
	if g.seq == 0 {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(g.dir, "snapshots", fmt.Sprintf("v%04d.md", g.seq)))
	if err != nil {
		return nil
	}
	return data
}

func (g *Guard) writeLastError(msg string) {
	writeAtomic(filepath.Join(g.dir, "last_error"), []byte(msg))
}

func (g *Guard) notify() {
	if g.meter != nil {
		g.meter(Stats{Snapshots: g.seq, PrefixBreaks: g.prefixBreaks, LastWrite: g.lastWrite})
	}
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
