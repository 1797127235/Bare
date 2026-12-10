package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// NewSessionID makes a sortable, collision-resistant session id.
func NewSessionID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("s-%s-%d-%s", time.Now().Format("20060102-150405"), os.Getpid(), hex.EncodeToString(b[:]))
}

// WorkspaceDir is the persistent folder for a "No project" conversation.
func WorkspaceDir(sid string) string { return filepath.Join(DataDir(), "workspaces", sid) }

// IsWorkspaceCwd reports whether cwd is one of Bare's managed workspaces.
func IsWorkspaceCwd(cwd string) bool {
	root := filepath.Clean(filepath.Join(DataDir(), "workspaces"))
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	return abs != root && strings.HasPrefix(abs, root+string(filepath.Separator))
}

// ListSessionMetas reads every session header, newest first.
func ListSessionMetas() []SessionMeta {
	root := filepath.Join(DataDir(), "sessions")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]SessionMeta, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := LoadSessionMeta(filepath.Join(root, e.Name()))
		if err != nil || meta.ID == "" || meta.Cwd == "" {
			continue
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

// SessionLocked reports whether another process holds this session's lock.
func SessionLocked(id string) bool {
	dir := SessionDir(id)
	f, err := os.OpenFile(filepath.Join(dir, "session.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := flockExclusive(f); err != nil {
		return true
	}
	_ = flockUnlock(f)
	return false
}

// UpdateSessionMeta loads, mutates, and stores a session header not currently
// mounted by this process. It refuses to write a session another process is
// running.
func UpdateSessionMeta(id string, fn func(*SessionMeta)) (SessionMeta, error) {
	dir := SessionDir(id)
	if SessionLocked(id) {
		return SessionMeta{}, fmt.Errorf("session %s is running in another process", id)
	}
	meta, err := LoadSessionMeta(dir)
	if err != nil {
		return SessionMeta{}, err
	}
	fn(&meta)
	meta.UpdatedAt = time.Now()
	if err := SaveSessionMeta(dir, meta); err != nil {
		return SessionMeta{}, err
	}
	return meta, nil
}

// DeleteSession moves a conversation to Trash without touching its files.
func DeleteSession(id string) error {
	_, err := UpdateSessionMeta(id, func(m *SessionMeta) {
		now := time.Now()
		m.DeletedAt = &now
		m.Unread = false
		m.LastStatus = "idle"
	})
	return err
}

// RestoreSession takes a conversation out of Trash.
func RestoreSession(id string) error {
	_, err := UpdateSessionMeta(id, func(m *SessionMeta) { m.DeletedAt = nil })
	return err
}

// PurgeSession permanently removes a deleted conversation's Bare state. The
// working directory and its files are never removed.
func PurgeSession(id string) error {
	if SessionLocked(id) {
		return fmt.Errorf("session %s is running", id)
	}
	meta, err := LoadSessionMeta(SessionDir(id))
	if err != nil {
		return err
	}
	if meta.DeletedAt == nil {
		return errors.New("session is not in Trash")
	}
	return os.RemoveAll(SessionDir(id))
}

// RenameSession changes the sidebar title.
func RenameSession(id, title string) (SessionMeta, error) {
	title = strings.TrimSpace(title)
	if len([]rune(title)) > 120 {
		title = string([]rune(title)[:120])
	}
	return UpdateSessionMeta(id, func(m *SessionMeta) { m.Title = title })
}

// SetPinned pins or unpins a conversation.
func SetPinned(id string, pinned bool) (SessionMeta, error) {
	return UpdateSessionMeta(id, func(m *SessionMeta) { m.Pinned = pinned })
}

// SetArchived archives or unarchives a conversation.
func SetArchived(id string, archived bool) (SessionMeta, error) {
	return UpdateSessionMeta(id, func(m *SessionMeta) { m.Archived = archived })
}

// MarkRead clears a conversation's unread flag.
func MarkRead(id string) (SessionMeta, error) {
	return UpdateSessionMeta(id, func(m *SessionMeta) { m.Unread = false })
}

// SetSessionStatus records the last turn outcome for Activity and recovery.
func SetSessionStatus(id, status, lastError string) (SessionMeta, error) {
	return UpdateSessionMeta(id, func(m *SessionMeta) {
		m.LastStatus = status
		m.LastError = lastError
	})
}

// AddSessionUsage accumulates one turn's token usage.
func AddSessionUsage(id string, in, out, reasoning, cacheRead, cacheCreation int64, context int) (SessionMeta, error) {
	return UpdateSessionMeta(id, func(m *SessionMeta) {
		m.Usage.Add(in, out, reasoning, cacheRead, cacheCreation, context)
	})
}

// SearchHit is one conversation matching a search.
type SearchHit struct {
	SessionMeta
	Snippet string `json:"snippet,omitempty"`
	Match   string `json:"match,omitempty"` // title | path | content
}

// SearchSessions searches titles, working directories, and transcript text.
// Deleted and archived conversations are included only when asked for.
func SearchSessions(query string, includeArchived, includeDeleted bool) []SearchHit {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var out []SearchHit
	for _, meta := range ListSessionMetas() {
		if meta.DeletedAt != nil && !includeDeleted {
			continue
		}
		if meta.Archived && !includeArchived {
			continue
		}
		hit := SearchHit{SessionMeta: meta}
		if strings.Contains(strings.ToLower(meta.Title), q) {
			hit.Match = "title"
			out = append(out, hit)
			continue
		}
		if strings.Contains(strings.ToLower(meta.Cwd), q) {
			hit.Match = "path"
			out = append(out, hit)
			continue
		}
		data, err := os.ReadFile(filepath.Join(SessionDir(meta.ID), "context", "transcript.md"))
		if err != nil {
			continue
		}
		text := string(data)
		at := strings.Index(strings.ToLower(text), q)
		if at < 0 {
			continue
		}
		start := at - 80
		if start < 0 {
			start = 0
		}
		end := at + len(q) + 120
		if end > len(text) {
			end = len(text)
		}
		snippet := strings.ReplaceAll(text[start:end], "\n", " ")
		hit.Match, hit.Snippet = "content", strings.TrimSpace(snippet)
		out = append(out, hit)
		if len(out) >= 100 {
			break
		}
	}
	return out
}

// Draft is the per-conversation composer state. It lives beside the session
// header so a frontend can restore text and attachments after a restart.
type Draft struct {
	Text        string    `json:"text,omitempty"`
	Attachments []string  `json:"attachments,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

func draftPath(id string) string { return filepath.Join(SessionDir(id), "draft.json") }

// LoadDraft reads a session's draft; a missing draft is empty.
func LoadDraft(id string) Draft {
	data, err := os.ReadFile(draftPath(id))
	if err != nil {
		return Draft{}
	}
	var d Draft
	if json.Unmarshal(data, &d) != nil {
		return Draft{}
	}
	return d
}

// SaveDraft atomically stores a session's draft. Text is capped so a runaway
// paste cannot grow the state file without bound.
func SaveDraft(id string, d Draft) error {
	if len(d.Text) > 1<<20 {
		d.Text = d.Text[:1<<20]
	}
	d.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(SessionDir(id), 0755); err != nil {
		return err
	}
	tmp := draftPath(id) + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, draftPath(id))
}
