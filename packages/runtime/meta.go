package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Usage is the token accounting kept with a session. Context is the estimated
// size of the next request after the last finished turn.
type Usage struct {
	Input         int64     `json:"input,omitempty"`
	Output        int64     `json:"output,omitempty"`
	Reasoning     int64     `json:"reasoning,omitempty"`
	CacheRead     int64     `json:"cache_read,omitempty"`
	CacheCreation int64     `json:"cache_creation,omitempty"`
	Turns         int       `json:"turns,omitempty"`
	Context       int       `json:"context,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
}

// Add accumulates one turn's usage.
func (u *Usage) Add(in, out, reasoning, cacheRead, cacheCreation int64, context int) {
	u.Input += in
	u.Output += out
	u.Reasoning += reasoning
	u.CacheRead += cacheRead
	u.CacheCreation += cacheCreation
	u.Turns++
	u.Context = context
	u.UpdatedAt = time.Now()
}

// SessionMeta is the small, self-describing header stored as session.json.
// The transcript stays the conversation; this file tells a frontend what the
// session is, how it is organized, and when it last moved.
type SessionMeta struct {
	ID          string     `json:"id"`
	Cwd         string     `json:"cwd"`
	Model       string     `json:"model,omitempty"`
	ModelDetail string     `json:"model_detail,omitempty"`
	Title       string     `json:"title,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Pinned      bool       `json:"pinned,omitempty"`
	Archived    bool       `json:"archived,omitempty"`
	DeletedAt   *time.Time `json:"deleted_at,omitempty"`
	NoProject   bool       `json:"no_project,omitempty"`
	Unread      bool       `json:"unread,omitempty"`
	LastStatus  string     `json:"last_status,omitempty"` // idle | running | failed | stopped
	LastError   string     `json:"last_error,omitempty"`
	Usage       Usage      `json:"usage,omitempty"`
}

const sessionMetaFile = "session.json"

// LoadSessionMeta reads session.json from a session directory.
func LoadSessionMeta(dir string) (SessionMeta, error) {
	data, err := os.ReadFile(filepath.Join(dir, sessionMetaFile))
	if err != nil {
		return SessionMeta{}, err
	}
	var meta SessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return SessionMeta{}, err
	}
	return meta, nil
}

// SaveSessionMeta writes session.json atomically. It is exported so a host can
// rename, pin, archive, or trash a session without holding its mount open.
func SaveSessionMeta(dir string, meta SessionMeta) error {
	return saveSessionMeta(dir, meta)
}

func saveSessionMeta(dir string, meta SessionMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, sessionMetaFile+".tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, sessionMetaFile))
}

// titleOf turns the first user message into one short sidebar line.
func titleOf(input string) string {
	line := strings.Join(strings.Fields(input), " ")
	r := []rune(line)
	if len(r) > 64 {
		return string(r[:63]) + "…"
	}
	return line
}
