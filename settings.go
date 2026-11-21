package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	minStopPercent      = 60
	maxStopPercent      = 99
	defaultSettingsFile = "claude-cache-keepalive.settings.json"
)

type persistedSettings struct {
	StopPercent int   `json:"stop_percent"`
	GuardChat   *bool `json:"guard_chat,omitempty"`
}

var (
	settingsPath    string
	persistSettings = true
)

func clampStopPercent(stop int) int {
	if stop < minStopPercent {
		return minStopPercent
	}
	if stop > maxStopPercent {
		return maxStopPercent
	}
	return stop
}

func stopPercentFromReserve(reserve int) int {
	if reserve <= 0 {
		reserve = defaultReservePct
	}
	return clampStopPercent(100 - reserve)
}

func resolvedSettingsPath() string {
	if settingsPath != "" {
		return settingsPath
	}
	if persistSettings {
		return defaultSettingsFile
	}
	return ""
}

const (
	guardModeOff     = "off"
	guardModeBlock   = "block"
	guardModeMigrate = "migrate"
	settingsVersion  = 2
)

// accountSettingsJSON is one settings block on disk. Zero values mean
// "inherit": defaults inherit from plugin config, accounts from defaults.
type accountSettingsJSON struct {
	StopPercent   int    `json:"stop_percent,omitempty"`
	GuardMode     string `json:"guard_mode,omitempty"`
	AutoKeepalive *bool  `json:"auto_keepalive,omitempty"`
}

type persistedSettingsV2 struct {
	Version  int                            `json:"version"`
	Defaults accountSettingsJSON            `json:"defaults"`
	Accounts map[string]accountSettingsJSON `json:"accounts,omitempty"`
	DiagLog  *bool                          `json:"diag_log,omitempty"`
}

type accountSettingsPatch struct {
	StopPercent   *int
	GuardMode     *string
	AutoKeepalive *bool
}

type resolvedAccountSettings struct {
	StopPercent   int
	GuardMode     string
	AutoKeepalive bool
}

var settingsState persistedSettingsV2

func normalizeGuardMode(raw string) (string, bool) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case guardModeOff, "0", "false":
		return guardModeOff, true
	case guardModeBlock, "1", "true", "on":
		return guardModeBlock, true
	case guardModeMigrate:
		return guardModeMigrate, true
	default:
		return "", false
	}
}

func overlaySettings(base resolvedAccountSettings, over accountSettingsJSON) resolvedAccountSettings {
	if over.StopPercent != 0 {
		base.StopPercent = clampStopPercent(over.StopPercent)
	}
	if mode, ok := normalizeGuardMode(over.GuardMode); ok {
		base.GuardMode = mode
	}
	if over.AutoKeepalive != nil {
		base.AutoKeepalive = *over.AutoKeepalive
	}
	return base
}

func resolvedAccountSettingsLocked(key string) resolvedAccountSettings {
	out := resolvedAccountSettings{
		StopPercent: stopPercentFromReserve(cfg.ReservePercent),
		GuardMode:   guardModeOff,
	}
	if cfg.guardChat() {
		out.GuardMode = guardModeBlock
	}
	out = overlaySettings(out, settingsState.Defaults)
	if acct, ok := settingsState.Accounts[key]; ok {
		out = overlaySettings(out, acct)
	}
	return out
}

func resolvedAccountSettingsFor(key string) resolvedAccountSettings {
	mu.Lock()
	defer mu.Unlock()
	return resolvedAccountSettingsLocked(key)
}

func setStopPercent(stop int) int {
	stop = clampStopPercent(stop)
	mu.Lock()
	cfg.ReservePercent = 100 - stop
	settingsState.Defaults.StopPercent = stop
	mu.Unlock()
	writePersistedSettings()
	return stop
}

func setGuardChat(on bool) {
	mu.Lock()
	cfg.GuardChat = &on
	settingsState.Defaults.GuardMode = guardModeOff
	if on {
		settingsState.Defaults.GuardMode = guardModeBlock
	}
	mu.Unlock()
	writePersistedSettings()
}

func applySettingsPatch(cur accountSettingsJSON, patch accountSettingsPatch) accountSettingsJSON {
	if patch.StopPercent != nil {
		cur.StopPercent = clampStopPercent(*patch.StopPercent)
	}
	if patch.GuardMode != nil {
		if mode, ok := normalizeGuardMode(*patch.GuardMode); ok {
			cur.GuardMode = mode
		}
	}
	if patch.AutoKeepalive != nil {
		v := *patch.AutoKeepalive
		cur.AutoKeepalive = &v
	}
	return cur
}

func setAccountSettings(key string, patch accountSettingsPatch) resolvedAccountSettings {
	mu.Lock()
	if settingsState.Accounts == nil {
		settingsState.Accounts = map[string]accountSettingsJSON{}
	}
	settingsState.Accounts[key] = applySettingsPatch(settingsState.Accounts[key], patch)
	out := resolvedAccountSettingsLocked(key)
	mu.Unlock()
	writePersistedSettings()
	return out
}

// clearAccountSettings drops an account's overrides so it inherits the
// defaults again.
func clearAccountSettings(key string) resolvedAccountSettings {
	mu.Lock()
	delete(settingsState.Accounts, key)
	out := resolvedAccountSettingsLocked(key)
	mu.Unlock()
	writePersistedSettings()
	return out
}

// setDefaultSettings patches the defaults block every account inherits.
func setDefaultSettings(patch accountSettingsPatch) {
	mu.Lock()
	settingsState.Defaults = applySettingsPatch(settingsState.Defaults, patch)
	if patch.StopPercent != nil {
		cfg.ReservePercent = 100 - clampStopPercent(*patch.StopPercent)
	}
	if patch.GuardMode != nil {
		on := settingsState.Defaults.GuardMode != guardModeOff
		cfg.GuardChat = &on
	}
	mu.Unlock()
	writePersistedSettings()
}

func resetSettingsStateForTest() {
	mu.Lock()
	settingsState = persistedSettingsV2{}
	mu.Unlock()
}

// settingsWriteMu serializes the whole save (snapshot, write, rename) so an
// older snapshot can never land after a newer one. Order: settingsWriteMu, then mu.
var settingsWriteMu sync.Mutex

func writePersistedSettings() {
	settingsWriteMu.Lock()
	defer settingsWriteMu.Unlock()
	mu.Lock()
	state := settingsState
	state.Version = settingsVersion
	if state.Defaults.StopPercent == 0 {
		state.Defaults.StopPercent = stopPercentFromReserve(cfg.ReservePercent)
	}
	if state.Defaults.GuardMode == "" {
		state.Defaults.GuardMode = guardModeOff
		if cfg.guardChat() {
			state.Defaults.GuardMode = guardModeBlock
		}
	}
	path := resolvedSettingsPath()
	raw, err := json.MarshalIndent(state, "", "  ")
	mu.Unlock()
	if path == "" || err != nil {
		return
	}
	_ = writeFileAtomic(path, raw, 0o644)
}

// writeFileAtomic writes to a temp file in the same directory and renames it
// over path, so a crash or a concurrent reader never sees a half file.
func writeFileAtomic(path string, raw []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, perm)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

// loadSettingsState reads the settings file. A v1 file (stop_percent /
// guard_chat at top level) is migrated into defaults with auto keepalive on,
// so sessions that were already being kept alive keep going after upgrade.
func loadSettingsState() (state persistedSettingsV2, migratedRaw []byte, ok bool) {
	path := resolvedSettingsPath()
	if path == "" {
		return persistedSettingsV2{}, nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return persistedSettingsV2{}, nil, false
	}
	var probe struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return persistedSettingsV2{}, nil, false
	}
	if probe.Version >= settingsVersion {
		if err := json.Unmarshal(raw, &state); err != nil {
			return persistedSettingsV2{}, nil, false
		}
		return state, nil, true
	}
	var v1 persistedSettings
	if err := json.Unmarshal(raw, &v1); err != nil {
		return persistedSettingsV2{}, nil, false
	}
	on := true
	state = persistedSettingsV2{Version: settingsVersion, Defaults: accountSettingsJSON{AutoKeepalive: &on}}
	if v1.StopPercent != 0 {
		state.Defaults.StopPercent = clampStopPercent(v1.StopPercent)
	}
	if v1.GuardChat != nil {
		state.Defaults.GuardMode = guardModeOff
		if *v1.GuardChat {
			state.Defaults.GuardMode = guardModeBlock
		}
	}
	return state, raw, true
}

func backupV1Settings(raw []byte) {
	path := resolvedSettingsPath()
	if path == "" || len(raw) == 0 {
		return
	}
	bak := path + ".v1.bak"
	if _, err := os.Stat(bak); err == nil {
		return
	}
	_ = os.WriteFile(bak, raw, 0o644)
}

func parseGuardQuery(raw string) (bool, bool) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "1", "true", "on":
		return true, true
	case "0", "false", "off":
		return false, true
	default:
		return false, false
	}
}

func parseStopQuery(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return clampStopPercent(n), true
}
