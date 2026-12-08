package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// Methods newer than the v7 SDK the plugin builds against. The ABI is JSON,
// so the plugin carries its own request/response shapes.
const (
	methodHostAuthList                = "host.auth.list"
	methodHostAuthGet                 = "host.auth.get"
	methodHostModelExecute            = "host.model.execute"
	methodHostRoutingSetSessionPolicy = "host.routing.set_session_policy"
)

// hostCall is swapped in tests; production goes through the C host API.
var hostCall = callHost

// hostModelExecRequest mirrors pluginapi.HostModelExecutionRequest. AuthID
// pins the call to one credential, so keepalive never lands on another
// account's cache.
type hostModelExecRequest struct {
	EntryProtocol string      `json:"entry_protocol"`
	ExitProtocol  string      `json:"exit_protocol"`
	Model         string      `json:"model"`
	Stream        bool        `json:"stream"`
	Body          []byte      `json:"body"`
	Headers       http.Header `json:"headers"`
	AuthID        string      `json:"auth_id,omitempty"`
	Path          string      `json:"path,omitempty"`
}

type hostModelExecResponse struct {
	StatusCode int    `json:"status_code"`
	Body       []byte `json:"body"`
}

// keepaliveUsage is the Claude usage block of one keepalive reply.
type keepaliveUsage struct {
	Detail pluginapi.UsageDetail
	OK     bool
}

// executeKeepalive sends one keepalive through host.model.execute. Upstream
// errors come back as the host's error text, unchanged. On success it also
// returns the reply's own usage, so the result is tied to this ping only.
func executeKeepalive(req hostModelExecRequest) (keepaliveUsage, error) {
	raw, err := hostCall(methodHostModelExecute, req)
	if err != nil {
		return keepaliveUsage{}, err
	}
	var resp hostModelExecResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return keepaliveUsage{}, fmt.Errorf("decode %s: %w", methodHostModelExecute, err)
	}
	if resp.StatusCode == 0 || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return parseKeepaliveUsage(resp.Body), nil
	}
	msg := strings.TrimSpace(string(resp.Body))
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return keepaliveUsage{}, fmt.Errorf("%d %s", resp.StatusCode, msg)
}

func parseKeepaliveUsage(body []byte) keepaliveUsage {
	u := gjson.GetBytes(body, "usage")
	if !u.IsObject() {
		return keepaliveUsage{}
	}
	return keepaliveUsage{OK: true, Detail: pluginapi.UsageDetail{
		InputTokens:         u.Get("input_tokens").Int(), // raw, like CPA's usage records
		OutputTokens:        u.Get("output_tokens").Int(),
		CacheReadTokens:     u.Get("cache_read_input_tokens").Int(),
		CacheCreationTokens: u.Get("cache_creation_input_tokens").Int(),
	}}
}

// selectedAuthFromMetadata reads the credential CPA picked for this attempt.
func selectedAuthFromMetadata(meta map[string]any) (authID, authIndex string) {
	return metadataString(meta["selected_auth_id"]), metadataString(meta["selected_auth_index"])
}

func metadataString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case json.Number:
		return t.String()
	default:
		return ""
	}
}

type hostAuthFile struct {
	ID        string `json:"id"`
	AuthIndex string `json:"auth_index"`
	Provider  string `json:"provider"`
	Type      string `json:"type"`
	Email     string `json:"email"`
	Label     string `json:"label"`
	Disabled  bool   `json:"disabled"`
}

type routingPolicyRequest struct {
	AuthIndex   string     `json:"auth_index,omitempty"`
	AuthID      string     `json:"auth_id,omitempty"`
	ExcludeNew  bool       `json:"exclude_new,omitempty"`
	ForceRebind bool       `json:"force_rebind,omitempty"`
	Until       *time.Time `json:"until,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	Clear       bool       `json:"clear,omitempty"`
}

type routingPolicyResponse struct {
	Supported   bool `json:"supported"`
	Active      bool `json:"active"`
	ExcludeNew  bool `json:"exclude_new,omitempty"`
	ForceRebind bool `json:"force_rebind,omitempty"`
}

// routingPolicy is what the plugin wants CPA to do with one account.
type routingPolicy struct {
	ExcludeNew  bool
	ForceRebind bool
	Until       time.Time
	// Guessed is set when Until is a fallback, not a known reset time.
	Guessed bool
}

func (p routingPolicy) active() bool { return p.ExcludeNew || p.ForceRebind }

var lastPushedPolicy = map[string]routingPolicy{}

func isUnsupportedHostMethod(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unsupported host callback") || strings.Contains(msg, "unknown_method") || strings.Contains(msg, "unknown method")
}

// methodPresent asks the host for a method with a payload it cannot decode.
// A decode error proves the method exists without side effects; only an
// "unsupported" error means it is missing.
func methodPresent(method string) bool {
	_, err := hostCall(method, map[string]any{"stream": "probe", "exclude_new": "probe"})
	return err == nil || !isUnsupportedHostMethod(err)
}

// listClaudeAuths returns the enabled Claude credentials.
func listClaudeAuths() ([]hostAuthFile, error) {
	all, err := listAllClaudeAuths()
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, f := range all {
		if !f.Disabled {
			out = append(out, f)
		}
	}
	return out, nil
}

// listAllClaudeAuths returns every Claude credential, disabled ones too.
func listAllClaudeAuths() ([]hostAuthFile, error) {
	raw, err := hostCall(methodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Files []hostAuthFile `json:"files"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode auth list: %w", err)
	}
	out := resp.Files[:0]
	for _, f := range resp.Files {
		p := strings.ToLower(strings.TrimSpace(f.Provider))
		if p == "" {
			p = strings.ToLower(strings.TrimSpace(f.Type))
		}
		if p != "claude" {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

const labelRefreshEvery = 30 * time.Second

var lastLabelRefresh time.Time

// refreshMissingLabels names accounts that only started serving after the
// startup auth scan, e.g. a credential that was disabled at startup and
// enabled later. It reads the full auth list (disabled entries included)
// but only fills labels of ledgers that already exist, so it never adds an
// account card. Rate limited; a no-op when every account has a name.
func refreshMissingLabels(now time.Time) {
	mu.Lock()
	missing := false
	for _, l := range ledgers {
		if l != nil && l.Key != unownedAccountKey && strings.TrimSpace(l.Label) == "" {
			missing = true
			break
		}
	}
	if !missing || !hostCaps.Probed || (!lastLabelRefresh.IsZero() && now.Sub(lastLabelRefresh) < labelRefreshEvery) {
		mu.Unlock()
		return
	}
	lastLabelRefresh = now
	mu.Unlock()
	files, err := listAllClaudeAuths()
	if err != nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, f := range files {
		label := authLabel(f)
		if label == "" {
			continue
		}
		id, idx := strings.TrimSpace(f.ID), strings.TrimSpace(f.AuthIndex)
		for _, l := range ledgers {
			if l == nil || strings.TrimSpace(l.Label) != "" {
				continue
			}
			if (id != "" && l.AuthID == id) || (idx != "" && l.AuthIndex == idx) {
				l.Label = label
			}
		}
	}
}

func authLabel(f hostAuthFile) string {
	if s := strings.TrimSpace(f.Label); s != "" {
		return s
	}
	return strings.TrimSpace(f.Email)
}

// refreshHostState probes what this CPA supports and seeds every Claude
// account from its persisted quota snapshot. It never logs auth contents.
func refreshHostState(now time.Time) (hostCapabilities, int) {
	caps := hostCapabilities{Probed: true, ModelExecute: methodPresent(methodHostModelExecute)}
	auths, err := listClaudeAuths()
	if err != nil {
		_ = hostLog("claude-cache-keepalive: auth list unavailable: " + err.Error())
	}
	seeded := 0
	for _, f := range auths {
		if f.AuthIndex == "" {
			continue
		}
		raw, errGet := hostCall(methodHostAuthGet, map[string]string{"auth_index": f.AuthIndex})
		var label = authLabel(f)
		if errGet == nil {
			var resp struct {
				JSON json.RawMessage `json:"json"`
			}
			if json.Unmarshal(raw, &resp) == nil {
				if snap, ok := parseQuotaSnapshot(resp.JSON); ok {
					applyQuotaSnapshot(f.ID, f.AuthIndex, label, snap, now)
					seeded++
					continue
				}
			}
		}
		registerAccount(f.ID, f.AuthIndex, label)
	}
	if len(auths) > 0 {
		// Clearing is harmless and tells us whether session affinity is on.
		resp, errPolicy := pushRoutingPolicy(auths[0].ID, auths[0].AuthIndex, routingPolicy{}, "probe")
		caps.RoutingPolicy = errPolicy == nil && resp.Supported
	}
	mu.Lock()
	hostCaps = caps
	lastPushedPolicy = map[string]routingPolicy{}
	if err == nil && len(auths) > 0 {
		known := make(map[string]bool, len(auths))
		for _, f := range auths {
			if f.ID != "" {
				known[f.ID] = true
			}
		}
		dropOrphanOwnersLocked(known)
	}
	mu.Unlock()
	return caps, seeded
}

func registerAccount(authID, authIndex, label string) {
	mu.Lock()
	defer mu.Unlock()
	l := ledgerLocked(accountKey(authID, authIndex))
	if authID != "" {
		l.AuthID = authID
	}
	if authIndex != "" {
		l.AuthIndex = authIndex
	}
	if label != "" {
		l.Label = label
	}
}

func pushRoutingPolicy(authID, authIndex string, p routingPolicy, reason string) (routingPolicyResponse, error) {
	req := routingPolicyRequest{Reason: reason}
	if authID != "" {
		req.AuthID = authID
	} else {
		req.AuthIndex = authIndex
	}
	if p.active() {
		req.ExcludeNew = p.ExcludeNew || p.ForceRebind
		req.ForceRebind = p.ForceRebind
		if !p.Until.IsZero() {
			until := p.Until.UTC()
			req.Until = &until
		}
	} else {
		req.Clear = true
	}
	raw, err := hostCall(methodHostRoutingSetSessionPolicy, req)
	if err != nil {
		return routingPolicyResponse{}, err
	}
	var resp routingPolicyResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return routingPolicyResponse{}, fmt.Errorf("decode routing policy: %w", err)
	}
	return resp, nil
}

// desiredRoutingPolicyLocked maps an account's guard mode and status to the
// CPA routing policy (decision card §5): off never steers; block keeps
// existing sessions on the account and keeps new ones away; migrate and an
// exhausted account also move bound sessions elsewhere.
func desiredRoutingPolicyLocked(l *accountLedger, now time.Time) routingPolicy {
	snap := currentBudgetLocked(l, now)
	mode := resolvedAccountSettingsLocked(l.Key).GuardMode
	if mode == guardModeOff || (!snap.ChatOverLimit && !snap.KeepalivePaused) {
		return routingPolicy{}
	}
	until := l.fiveHourReset
	if until.IsZero() || !until.After(now) {
		until = l.limitHitUntil
	}
	guessed := false
	if until.IsZero() || !until.After(now) {
		until = now.Add(20 * time.Minute)
		guessed = true
	}
	p := routingPolicy{ExcludeNew: true, Until: until, Guessed: guessed}
	if mode == guardModeMigrate || snap.KeepalivePaused {
		p.ForceRebind = true
	}
	return p
}

// syncRoutingPolicies pushes only changes. It is a no-op until the host has
// been probed and supports routing policies; a failed push is retried on
// the next sync.
// policySyncMu serializes whole sync runs (compute, push, record) so an
// older policy can never reach CPA after a newer one. Order: policySyncMu, then mu.
var policySyncMu sync.Mutex

func syncRoutingPolicies(now time.Time) int {
	policySyncMu.Lock()
	defer policySyncMu.Unlock()
	type job struct {
		key, id, idx string
		p            routingPolicy
	}
	mu.Lock()
	if !hostCaps.RoutingPolicy {
		mu.Unlock()
		return 0
	}
	var jobs []job
	for key, l := range ledgers {
		if key == unownedAccountKey || (l.AuthID == "" && l.AuthIndex == "") {
			continue
		}
		want := desiredRoutingPolicyLocked(l, now)
		prev, seen := lastPushedPolicy[key]
		if seen && samePolicy(prev, want, now) {
			continue
		}
		if !seen && !want.active() {
			continue
		}
		jobs = append(jobs, job{key: key, id: l.AuthID, idx: l.AuthIndex, p: want})
	}
	mu.Unlock()
	pushed := 0
	for _, j := range jobs {
		reason := "claude-cache-keepalive: clear"
		if j.p.active() {
			reason = "claude-cache-keepalive: over stop line"
		}
		resp, err := pushRoutingPolicy(j.id, j.idx, j.p, reason)
		if err != nil {
			_ = hostLog("claude-cache-keepalive: routing policy push failed: " + err.Error())
			continue
		}
		mu.Lock()
		if !resp.Supported {
			hostCaps.RoutingPolicy = false
			mu.Unlock()
			return pushed
		}
		lastPushedPolicy[j.key] = j.p
		mu.Unlock()
		pushed++
	}
	return pushed
}

// samePolicy treats a still-running guessed expiry as unchanged so the
// fallback window does not cause a push on every sync.
func samePolicy(prev, want routingPolicy, now time.Time) bool {
	if prev.ExcludeNew != want.ExcludeNew || prev.ForceRebind != want.ForceRebind {
		return false
	}
	if !want.active() {
		return true
	}
	if prev.Until.Equal(want.Until) {
		return true
	}
	return want.Guessed && prev.Until.After(now.Add(time.Minute))
}
