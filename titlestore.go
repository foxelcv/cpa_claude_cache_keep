package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Session titles live in memory with the sessions, so a CPA restart used to
// lose them, and Claude Code names a session only once, at its start. The
// title store keeps Claude Code's title and the user's own name on disk,
// keyed by session id, and gives them back when the session shows up again.

const (
	defaultTitlesFile = "claude-cache-keepalive.titles.json"
	titleStoreMax     = 500
	titleStoreMaxAge  = 30 * 24 * time.Hour
	titleStoreVersion = 1
)

type savedTitle struct {
	AI     string    `json:"ai,omitempty"`
	Custom string    `json:"custom,omitempty"`
	At     time.Time `json:"at"`
}

type persistedTitles struct {
	Version  int                   `json:"version"`
	Sessions map[string]savedTitle `json:"sessions"`
}

var (
	savedTitles  = map[string]savedTitle{} // guarded by mu
	titlesPath   string                    // tests set this
	titleWriteMu sync.Mutex                // order: titleWriteMu, then mu
	// titlesDirty marks a change made where the caller cannot write yet
	// (a re-key inside upsert). Guarded by mu.
	titlesDirty bool
)

func resolvedTitlesPath() string {
	if titlesPath != "" {
		return titlesPath
	}
	settings := resolvedSettingsPath()
	if settings == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(settings), defaultTitlesFile)
}

// loadSavedTitles reads the store; a missing or broken file means none.
func loadSavedTitles() map[string]savedTitle {
	out := map[string]savedTitle{}
	path := resolvedTitlesPath()
	if path == "" {
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return out
	}
	var state persistedTitles
	if json.Unmarshal(raw, &state) != nil {
		return out
	}
	for id, t := range state.Sessions {
		if id != "" && (t.AI != "" || t.Custom != "") {
			out[id] = t
		}
	}
	return out
}

// rememberTitleLocked records a change; it reports whether the store changed.
// Callers hold mu and call writeSavedTitles after unlocking.
func rememberTitleLocked(id string, ai, custom *string, now time.Time) bool {
	if id == "" {
		return false
	}
	if savedTitles == nil {
		savedTitles = map[string]savedTitle{}
	}
	cur := savedTitles[id]
	next := cur
	if ai != nil {
		next.AI = *ai
	}
	if custom != nil {
		next.Custom = *custom
	}
	if next.AI == cur.AI && next.Custom == cur.Custom {
		return false
	}
	if next.AI == "" && next.Custom == "" {
		delete(savedTitles, id)
		return true
	}
	next.At = now
	savedTitles[id] = next
	return true
}

// restoreTitleLocked fills a new session from the store. Callers hold mu.
func restoreTitleLocked(item *session) {
	if item == nil {
		return
	}
	t, ok := savedTitles[item.ID]
	if !ok {
		return
	}
	if item.AITitle == "" && t.AI != "" {
		item.AITitle = t.AI
	}
	if !item.CustomLabel && t.Custom != "" {
		item.CustomLabel = true
		item.Label = t.Custom
	}
}

// moveSavedTitleLocked carries a title to a session's new id. Callers hold mu.
func moveSavedTitleLocked(oldID, newID string) bool {
	t, ok := savedTitles[oldID]
	if !ok || oldID == newID {
		return false
	}
	delete(savedTitles, oldID)
	if _, exists := savedTitles[newID]; !exists {
		savedTitles[newID] = t
	}
	return true
}

func pruneSavedTitlesLocked(now time.Time) {
	for id, t := range savedTitles {
		if now.Sub(t.At) > titleStoreMaxAge {
			delete(savedTitles, id)
		}
	}
	for len(savedTitles) > titleStoreMax {
		var oldID string
		var oldAt time.Time
		for id, t := range savedTitles {
			if oldID == "" || t.At.Before(oldAt) {
				oldID, oldAt = id, t.At
			}
		}
		delete(savedTitles, oldID)
	}
}

func writeSavedTitles() {
	titleWriteMu.Lock()
	defer titleWriteMu.Unlock()
	mu.Lock()
	pruneSavedTitlesLocked(time.Now())
	state := persistedTitles{Version: titleStoreVersion, Sessions: make(map[string]savedTitle, len(savedTitles))}
	for id, t := range savedTitles {
		state.Sessions[id] = t
	}
	path := resolvedTitlesPath()
	mu.Unlock()
	if path == "" {
		return
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, raw, 0o644)
}
