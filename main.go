package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) {
		return 1;
	}
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
		stored_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pluginID      = "claude-cache-keepalive"
	pluginVersion = "0.13.0"
)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      pluginapi.Metadata       `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}

type registrationCapabilities struct {
	RequestInterceptor     bool `json:"request_interceptor"`
	ResponseInterceptor    bool `json:"response_interceptor"`
	StreamChunkInterceptor bool `json:"response_stream_interceptor"`
	ManagementAPI          bool `json:"management_api"`
	UsagePlugin            bool `json:"usage_plugin"`
}

type statusPage struct {
	Sessions          []session
	EnabledCount      int
	IntervalMin       int
	MaxTokens         int
	MaxSessions       int
	IdleEvictMin      int
	RetentionHours    int
	LastPingAt        time.Time
	LastPingError     string
	LoopStartedAt     time.Time
	NextPingAt        time.Time
	Now               time.Time
	Budget            budgetSnapshot
	QuotaLog          []quotaSample
	Version           string
	SubagentSkipped   int
	LastSubagentKind  string
	LastSubagentAt    time.Time
	LastSubagentLabel string
}

var (
	mu                sync.Mutex
	cfg               = defaultConfig()
	sessions          = map[string]*session{}
	lastPingAt        time.Time
	lastErr           string
	loopStartedAt     time.Time
	pinging           bool
	stopCh            chan struct{}
	subagentSkipped   int
	lastSubagentAt    time.Time
	lastSubagentKind  string
	lastSubagentLabel string
)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = len
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	stopLoop()
	flushSessionUsage()
	flushSessions(true)
}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister:
		applyHostSchema(request)
		applyConfig(request)
		startLoop()
		go refreshAndSync()
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodPluginReconfigure:
		applyHostSchema(request)
		applyConfig(request)
		startLoop()
		go refreshAndSync()
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodPluginShutdown:
		stopLoop()
		flushSessionUsage()
		flushSessions(true)
		return okEnvelope(map[string]any{})
	case pluginabi.MethodRequestInterceptBefore:
		return handleInterceptBefore(request)
	case pluginabi.MethodRequestInterceptAfter:
		return handleInterceptAfter(request)
	case pluginabi.MethodResponseInterceptStreamChunk:
		return handleStreamChunk(request)
	case pluginabi.MethodResponseInterceptAfter:
		return handleResponseAfter(request)
	case pluginabi.MethodUsageHandle:
		handleUsage(request)
		return okEnvelope(map[string]any{})
	case pluginabi.MethodManagementRegister:
		return okEnvelope(map[string]any{
			"routes": []map[string]string{
				{"Method": http.MethodGet, "Path": managementViewPath},
				{"Method": http.MethodPost, "Path": managementActionsPath},
			},
			"resources": []map[string]string{{
				"Path":        "/status",
				"Menu":        "缓存保活",
				"Description": "按对话分别保活 Claude prompt cache，可勾选开关。",
			}},
		})
	case pluginabi.MethodManagementHandle:
		return handleStatusRequest(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

// pluginSchemaVersion is 5 so the host stops resending up to 1 MiB of
// stream history with every chunk; the title reader needs only the current
// chunk. A host that reports an older schema gets that schema back and no
// stream interceptor (titles then come only from non-stream replies), so it
// can still load the plugin.
const (
	pluginSchemaVersion uint32 = 5
	// legacySchemaVersion is what 0.8.x registered with; used when the host
	// does not say which schema it speaks.
	legacySchemaVersion uint32 = 4
)

var registeredSchema = pluginSchemaVersion // guarded by mu

func negotiateSchema(host uint32) uint32 {
	switch {
	case host == 0:
		return legacySchemaVersion
	case host < pluginSchemaVersion:
		return host
	default:
		return pluginSchemaVersion
	}
}

func applyHostSchema(request []byte) {
	var req lifecycleRequest
	_ = json.Unmarshal(request, &req)
	mu.Lock()
	registeredSchema = negotiateSchema(req.SchemaVersion)
	mu.Unlock()
}

func pluginRegistration() registration {
	mu.Lock()
	schema := registeredSchema
	mu.Unlock()
	return registration{
		SchemaVersion: schema,
		Metadata: pluginapi.Metadata{
			Name:             pluginID,
			Version:          pluginVersion,
			Author:           "Banben07",
			GitHubRepository: "https://github.com/Banben07/cpa_claudec_keep",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "interval_minutes", Type: pluginapi.ConfigFieldTypeInteger, Description: "How often to replay enabled sessions. Default 50."},
				{Name: "max_tokens", Type: pluginapi.ConfigFieldTypeInteger, Description: "Output cap on keepalive pings. Default 1."},
				{Name: "max_sessions", Type: pluginapi.ConfigFieldTypeInteger, Description: "Max remembered conversations. Default 30, at most 100."},
				{Name: "session_retention_hours", Type: pluginapi.ConfigFieldTypeInteger, Description: "Sessions are saved to disk and survive restarts; drop any session whose last real chat is older than this. Default 72 (3 days). 0 keeps them until replaced."},
				{Name: "idle_evict_minutes", Type: pluginapi.ConfigFieldTypeInteger, Description: "Optional: drop unchecked sessions sooner, after this idle time. Default 0 (off; session_retention_hours applies)."},
				{Name: "window_minutes", Type: pluginapi.ConfigFieldTypeInteger, Description: "Usage window matching Claude's 5-hour session limit. Default 300."},
				{Name: "stop_percent", Type: pluginapi.ConfigFieldTypeInteger, Description: "Stop CPA chat at this 5-hour utilization percent. Default 95. Status page can change it; 60-99."},
				{Name: "reserve_percent", Type: pluginapi.ConfigFieldTypeInteger, Description: "How much of the 5-hour window to leave after stop_percent. Default 5. Ignored if stop_percent is set."},
				{Name: "five_hour_budget", Type: pluginapi.ConfigFieldTypeInteger, Description: "Fallback weighted budget if upstream 5h headers are missing. 0 uses Anthropic utilization headers."},
				{Name: "guard_chat", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Default guard on/off (block when true, off when false). The status page sets block/migrate/off per account. Default true."},
				{Name: "diag_log", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Write one host log line per Claude request and title reply (title diagnostics, 0.9.5). Default true; the status page can switch it."},
				{Name: "messages_url", Type: pluginapi.ConfigFieldTypeString, Description: "Deprecated since 0.9.0 and ignored; keepalive goes through host.model.execute pinned to the session's credential."},
			},
		},
		Capabilities: registrationCapabilities{
			RequestInterceptor:     true,
			ResponseInterceptor:    true,
			StreamChunkInterceptor: schema >= pluginSchemaVersion,
			ManagementAPI:          true,
			UsagePlugin:            true,
		},
	}
}

func applyConfig(request []byte) {
	var req lifecycleRequest
	if len(request) > 0 {
		_ = json.Unmarshal(request, &req)
	}
	next := parseConfig(req.ConfigYAML)
	state, v1Raw, loaded := loadSettingsState()
	titles := loadSavedTitles()
	loadSessionUsage()
	mu.Lock()
	cfg = next
	if loaded {
		settingsState = state
	}
	for id, t := range titles {
		if _, ok := savedTitles[id]; !ok {
			if savedTitles == nil {
				savedTitles = map[string]savedTitle{}
			}
			savedTitles[id] = t
		}
	}
	for _, item := range sessions {
		restoreTitleLocked(item)
	}
	mu.Unlock()
	if v1Raw != nil {
		backupV1Settings(v1Raw)
		writePersistedSettings()
	}
	if n := loadSavedSessions(time.Now()); n > 0 {
		_ = hostLog(fmt.Sprintf("claude-cache-keepalive: restored %d saved sessions", n))
	}
}

// handleInterceptAfter runs once CPA has picked the account. It records the
// session's owner from selected_auth metadata and applies that account's
// guard. Only block mode stops a request here: migrate and the exhausted
// state are handled by the routing policy, so a request that still lands on
// the account is let through. A blocked request does not update the
// snapshot because it never reaches upstream.
func handleInterceptAfter(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if isKeepaliveRequest(req.Headers) {
		noteRequestKind(req.RequestID, req.TraceID, "keepalive", time.Now())
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if !isClaudeUpstream(req.ToFormat, req.Model) || len(req.Body) == 0 {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	authID, authIndex := selectedAuthFromMetadata(req.Metadata)
	key := accountKey(authID, authIndex)
	if isKeepaliveCandidate(req.Body) {
		// No selected_auth metadata (older host) falls back to the unowned
		// ledger, which is fed by usage records without an account.
		if key != unownedAccountKey {
			mu.Lock()
			l := ledgerLocked(key)
			if authID != "" {
				l.AuthID = authID
			}
			if authIndex != "" {
				l.AuthIndex = authIndex
			}
			mu.Unlock()
		}
		if blockAppliesTo(key, time.Now()) &&
			shouldBlockChatForAccount(time.Now(), key, req.Model, req.Headers, req.Body) {
			return okEnvelope(chatGuardResponseFor(key))
		}
	}
	upsertSessionOwned(req.Model, req.SourceFormat, req.ToFormat, req.Headers, req.Body, authID, authIndex)
	observeRequest(req.RequestID, req.TraceID, req.Model, req.Headers, req.Body)
	return okEnvelope(pluginapi.RequestInterceptResponse{})
}

// observeRequest feeds the title diagnostics and the per-session usage
// table: it notes what kind of request this is so its usage record can be
// classified, and the session's working directory.
func observeRequest(requestID, traceID, model string, headers http.Header, body []byte) {
	now := time.Now()
	e := diagForRequest(model, headers, body, requestID)
	kind := reqKindMain
	switch {
	case e.Title:
		kind, e.Skip = reqKindTitle, "title"
	case e.Compact == "summary":
		kind, e.Skip = reqKindCompact, "compact-summary"
	case subagentKind(headers, body) != "":
		kind, e.Skip = reqKindSub, "subagent:"+subagentKind(headers, body)
	case !isKeepaliveCandidate(body):
		kind, e.Skip = "helper", "helper"
	}
	// Newer Claude Code identifies auxiliary/compaction requests explicitly.
	// Classification affects only usage context occupancy, not title logic.
	if kind == reqKindMain {
		switch strings.ToLower(headerGetCI(headers, "X-Claude-Code-Request-Class")) {
		case "compaction":
			kind = reqKindCompact
		case "subagent":
			kind = reqKindSub
		case "auxiliary", "workflow", "side_reply":
			kind = "helper"
		}
	}
	noteRequestKind(requestID, traceID, kind, now)
	if kind == reqKindMain {
		sid := claudeSessionID(headers, body)
		if sid == "" {
			sid = userIDSessionID(body) // CPA's second session source
		}
		noteSessionMeta(sid, model, workdirFromBody(body), hasLongContextBeta(headerGetCI(headers, "Anthropic-Beta")), now)
	}
	pushDiag(e)
}

// blockAppliesTo reports whether the block guard may stop a request on this
// account (decision card 5.8). Without CPA session routing, new sessions
// cannot be sent elsewhere, so a post-selection 429 would refuse requests a
// healthy account could serve: the guard stays off and the page says why.
// An exhausted account is handled by rebinding; a request that still lands
// there goes upstream so its own error comes back unchanged.
func blockAppliesTo(key string, now time.Time) bool {
	if resolvedAccountSettingsFor(key).GuardMode != guardModeBlock {
		return false
	}
	mu.Lock()
	routing := hostCaps.RoutingPolicy
	mu.Unlock()
	if !routing {
		return false
	}
	return accountStatus(key, now) != accountStatusExhausted
}

// handleInterceptBefore never blocks: before credential selection the
// account is unknown, and a session-level guess would stop requests CPA is
// about to route to a healthy account.
func handleInterceptBefore(raw []byte) ([]byte, error) {
	_ = raw
	return okEnvelope(pluginapi.RequestInterceptResponse{})
}

func handleUsage(raw []byte) {
	var rec pluginapi.UsageRecord
	if len(raw) == 0 {
		return
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return
	}
	keep := recordUsage(rec)
	if isClaudeUpstream(rec.Provider, rec.Model) || isClaudeUpstream("", rec.Model) {
		read, write := cacheTokensFromDetail(rec.Detail)
		if id, main := recordSessionUsage(raw, rec.Model, rec.Failed, keep, rec.Detail.InputTokens, rec.Detail.OutputTokens, read, write, rec.RequestedAt); main && read > 0 {
			clearCacheRebuild(id)
		}
	}
	go syncRoutingPolicies(time.Now())
}

// refreshAndSync runs after register: CPA keeps routing policies in memory
// only, so they are rebuilt from the account state on every start.
func refreshAndSync() {
	caps, seeded := refreshHostState(time.Now())
	_ = hostLog(fmt.Sprintf("claude-cache-keepalive: host model_execute=%v routing_policy=%v quota_snapshots=%d", caps.ModelExecute, caps.RoutingPolicy, seeded))
	syncRoutingPolicies(time.Now())
}

func handleStatusRequest(raw []byte) ([]byte, error) {
	var req pluginapi.ManagementRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return textResponse(http.StatusBadRequest, "invalid request")
		}
	}
	switch strings.TrimRight(strings.TrimSpace(req.Path), "/") {
	case managementViewPath:
		// CPA authenticates /v0/management routes before the plugin sees them.
		if !methodIs(req.Method, http.MethodGet) {
			return textResponse(http.StatusMethodNotAllowed, "method not allowed")
		}
		return viewResponse(renderStatusHTML())
	case managementActionsPath:
		if !methodIs(req.Method, http.MethodPost) {
			return textResponse(http.StatusMethodNotAllowed, "method not allowed")
		}
		q, err := parseActionBody(req.Body)
		if err != nil {
			return textResponse(http.StatusBadRequest, err.Error())
		}
		applyPageActions(q)
		return viewResponse(renderStatusHTML())
	}
	// Anything else is the public resource page (/v0/resource/plugins/<id>/status).
	// It is a static shell: no session data, and the query string is ignored,
	// so no state can be read or changed without the management key.
	if !methodIs(req.Method, http.MethodGet) {
		return textResponse(http.StatusMethodNotAllowed, "method not allowed")
	}
	return htmlResponse(renderShellHTML())
}

// applyPageActions applies the status page's writes. It only runs behind the
// authenticated management actions route.
func applyPageActions(q map[string][]string) bool {
	redirect := false
	if id := sanitizeSessionID(queryGet(q, "toggle")); id != "" {
		on := queryGet(q, "on")
		setSessionEnabled(id, on != "0")
		redirect = true
	}
	if id := sanitizeSessionID(queryGet(q, "forget")); id != "" {
		forgetSession(id)
		redirect = true
	}
	if id := sanitizeSessionID(queryGet(q, "rename")); id != "" {
		renameSession(id, queryGet(q, "name"))
		redirect = true
	}
	if id := sanitizeSessionID(queryGet(q, "ping")); id != "" {
		if err := pingSessionNow(id); err != nil {
			_ = hostLog(fmt.Sprintf("claude-cache-keepalive manual ping failed: %s", err.Error()))
		} else {
			_ = hostLog("claude-cache-keepalive manual ping ok")
		}
		redirect = true
	}
	if stop, ok := parseStopQuery(queryGet(q, "stop")); ok {
		setStopPercent(stop)
		redirect = true
	}
	if on, ok := parseGuardQuery(queryGet(q, "guard")); ok {
		setGuardChat(on)
		redirect = true
	}
	if key, ok := knownAccountKey(queryGet(q, "bulk")); ok {
		n := setAccountSessionsEnabled(key, queryGet(q, "on") != "0")
		_ = hostLog(fmt.Sprintf("claude-cache-keepalive bulk toggle: %d sessions", n))
		redirect = true
	}
	if patch, any := parseDefaultsPatch(q); any {
		setDefaultSettings(patch)
		go syncRoutingPolicies(time.Now())
		redirect = true
	}
	switch queryGet(q, "diag_log") {
	case "1":
		setDiagLog(true)
		redirect = true
	case "0":
		setDiagLog(false)
		redirect = true
	}
	if key, ok := knownAccountKey(queryGet(q, "account")); ok {
		if queryGet(q, "acc_reset") == "1" {
			clearAccountSettings(key)
			go syncRoutingPolicies(time.Now())
		} else if patch, any := parseAccountPatch(q); any {
			setAccountSettings(key, patch)
			go syncRoutingPolicies(time.Now())
		}
		redirect = true
	}
	return redirect
}

const (
	managementBase        = "/v0/management/plugins/" + pluginID
	managementViewPath    = managementBase + "/view"
	managementActionsPath = managementBase + "/actions"
)

// actionKeys are the only parameters the actions route accepts.
var actionKeys = map[string]bool{
	"toggle": true, "on": true, "forget": true, "rename": true, "name": true, "ping": true,
	"bulk": true, "account": true, "acc_stop": true, "acc_guard": true, "acc_auto": true, "acc_reset": true,
	"def_stop": true, "def_guard": true, "def_auto": true, "stop": true, "guard": true, "diag_log": true,
}

type actionBody struct {
	Params map[string]string `json:"params"`
}

func parseActionBody(body []byte) (url.Values, error) {
	if len(body) > 64<<10 {
		return nil, fmt.Errorf("body too large")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var in actionBody
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("invalid action JSON")
	}
	if len(in.Params) == 0 {
		return nil, fmt.Errorf("params missing")
	}
	q := url.Values{}
	for k, v := range in.Params {
		if !actionKeys[k] {
			return nil, fmt.Errorf("unknown parameter: %s", k)
		}
		q.Set(k, v)
	}
	return q, nil
}

func methodIs(got, want string) bool {
	got = strings.ToUpper(strings.TrimSpace(got))
	return got == want || (got == "" && want == http.MethodGet)
}

func textResponse(status int, msg string) ([]byte, error) {
	return okEnvelope(map[string]any{
		"StatusCode": status,
		"Headers": http.Header{
			"Content-Type":  []string{"text/plain; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		"Body": []byte(msg),
	})
}

func htmlResponse(body string) ([]byte, error) {
	return okEnvelope(map[string]any{
		"StatusCode": http.StatusOK,
		"Headers": http.Header{
			"Content-Type":  []string{"text/html; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		"Body": []byte(body),
	})
}

// viewResponse carries the rendered page for the script to patch in. It is
// sent as text/plain so edge proxies do not rewrite it: Cloudflare's email
// obfuscation replaces every address in a text/html body with
// "[email protected]", which hid the account emails.
func viewResponse(body string) ([]byte, error) {
	return okEnvelope(map[string]any{
		"StatusCode": http.StatusOK,
		"Headers": http.Header{
			"Content-Type":           []string{"text/plain; charset=utf-8"},
			"Cache-Control":          []string{"no-store"},
			"X-Content-Type-Options": []string{"nosniff"},
		},
		"Body": []byte(body),
	})
}

// knownAccountKey accepts only accounts the plugin has already seen, so a
// crafted query cannot create settings for arbitrary keys.
func knownAccountKey(raw string) (string, bool) {
	key := strings.TrimSpace(raw)
	if key == "" || len(key) > 256 {
		return "", false
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := ledgers[key]; ok {
		return key, true
	}
	// The page also lists accounts seen only as session owners.
	for _, item := range sessions {
		if item.AuthID == key {
			return key, true
		}
	}
	return key, false
}

func parseAccountPatch(query map[string][]string) (accountSettingsPatch, bool) {
	var patch accountSettingsPatch
	found := false
	if stop, ok := parseStopQuery(queryGet(query, "acc_stop")); ok {
		patch.StopPercent = &stop
		found = true
	}
	if mode, ok := normalizeGuardMode(queryGet(query, "acc_guard")); ok {
		patch.GuardMode = &mode
		found = true
	}
	switch queryGet(query, "acc_auto") {
	case "1", "true", "on":
		v := true
		patch.AutoKeepalive = &v
		found = true
	case "0", "false", "off":
		v := false
		patch.AutoKeepalive = &v
		found = true
	}
	return patch, found
}

// parseDefaultsPatch reads def_stop / def_guard / def_auto.
func parseDefaultsPatch(query map[string][]string) (accountSettingsPatch, bool) {
	renamed := map[string][]string{}
	for _, k := range []string{"stop", "guard", "auto"} {
		if v, ok := query["def_"+k]; ok {
			renamed["acc_"+k] = v
		}
	}
	if len(renamed) == 0 {
		return accountSettingsPatch{}, false
	}
	return parseAccountPatch(renamed)
}

func queryGet(query map[string][]string, key string) string {
	if query == nil {
		return ""
	}
	values := query[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func sanitizeSessionID(id string) string {
	id = strings.TrimSpace(strings.ToLower(id))
	if len(id) != 16 {
		return ""
	}
	for _, c := range id {
		hex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !hex {
			return ""
		}
	}
	return id
}

func startLoop() {
	stopLoop()
	mu.Lock()
	loopStartedAt = time.Now()
	mu.Unlock()
	ch := make(chan struct{})
	mu.Lock()
	stopCh = ch
	mu.Unlock()
	go pingLoop(ch)
}

func stopLoop() {
	mu.Lock()
	ch := stopCh
	stopCh = nil
	mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

const checkEvery = 30 * time.Second

func pingLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			syncRoutingPolicies(time.Now())
			flushSessionUsage()
			flushSessions(false)
			sent, n, err := pingOnce()
			if !sent {
				continue
			}
			mu.Lock()
			lastPingAt = time.Now()
			if err != nil {
				lastErr = err.Error()
			} else {
				lastErr = ""
			}
			mu.Unlock()
			if err != nil {
				_ = hostLog(fmt.Sprintf("claude-cache-keepalive ping failed (%d sessions): %s", n, err.Error()))
			} else {
				_ = hostLog(fmt.Sprintf("claude-cache-keepalive ping ok (%d sessions)", n))
			}
		}
	}
}

func pingOnce() (bool, int, error) {
	mu.Lock()
	if pinging {
		mu.Unlock()
		return false, 0, nil
	}
	pinging = true
	maxTokens := cfg.MaxTokens
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	mu.Unlock()
	defer func() {
		mu.Lock()
		pinging = false
		mu.Unlock()
	}()

	now := time.Now()
	var targets []session
	for _, snap := range dueSnapshots(now, interval) {
		if effectiveKeepalive(snap.ID, now).Auto {
			targets = append(targets, snap)
		}
	}
	if len(targets) == 0 {
		return false, 0, nil
	}
	var errs []string
	for _, snap := range targets {
		err := pingSession(snap, maxTokens)
		recordSessionPing(snap.ID, time.Now(), err)
		if err != nil {
			errs = append(errs, snap.Label+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return true, len(targets), fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return true, len(targets), nil
}

// pingSession replays the snapshot on the session's own account through
// host.model.execute. There is no HTTP fallback: without a pinned account
// the request could land on another account and miss the cache.
func pingSession(snap session, maxTokens int) error {
	if len(snap.Body) == 0 {
		return fmt.Errorf("empty snapshot")
	}
	if strings.TrimSpace(snap.AuthID) == "" {
		return fmt.Errorf("会话还没有归属账号")
	}
	body, err := limitOutput(snap.Body, maxTokens)
	if err != nil {
		return err
	}
	entry := snap.SourceFormat
	if entry == "" {
		entry = "claude"
	}
	exit := snap.ToFormat
	if exit == "" {
		exit = "claude"
	}
	// Claim the ping and confirm, in the same critical section, that the
	// session still belongs to the account in this snapshot. A session that
	// moved to another account since the snapshot is not replayed on the old
	// one, and one session never has two pings in flight.
	slot := keepaliveSlot(accountKey(snap.AuthID, snap.AuthIndex), snap.Model)
	mu.Lock()
	cur := sessions[snap.ID]
	switch {
	case cur == nil:
		mu.Unlock()
		return fmt.Errorf("没有这个会话")
	case cur.AuthID != snap.AuthID:
		mu.Unlock()
		return fmt.Errorf("会话已换到别的账号，这次保活取消")
	case pingInFlight[snap.ID]:
		mu.Unlock()
		return fmt.Errorf("这个会话正在保活")
	}
	pingInFlight[snap.ID] = true
	keepaliveInFlight[slot]++
	mu.Unlock()
	defer func() {
		mu.Lock()
		delete(pingInFlight, snap.ID)
		if keepaliveInFlight[slot]--; keepaliveInFlight[slot] <= 0 {
			delete(keepaliveInFlight, slot)
		}
		mu.Unlock()
	}()
	usage, err := executeKeepalive(hostModelExecRequest{
		EntryProtocol: entry,
		ExitProtocol:  exit,
		Model:         snap.Model,
		Body:          body,
		Headers:       copyPingHeaders(snap.Headers),
		AuthID:        snap.AuthID,
		Path:          "/v1/messages",
	})
	if err == nil && usage.OK {
		mu.Lock()
		if item := sessions[snap.ID]; item != nil && item.AuthID == snap.AuthID {
			item.LastPingUnits = weightedUnits(snap.Model, usage.Detail)
			read, write := cacheTokensFromDetail(usage.Detail)
			applyKeepaliveCacheResult(item, read, write)
		}
		mu.Unlock()
	}
	return err
}

func pingSessionNow(id string) error {
	snap, ok := cloneSessionByID(id)
	if !ok {
		return fmt.Errorf("没有这个会话")
	}
	if gate := effectiveKeepalive(id, time.Now()); !gate.Manual {
		err := fmt.Errorf("%s", gate.Reason)
		recordSessionPing(id, time.Now(), err)
		return err
	}
	mu.Lock()
	maxTokens := cfg.MaxTokens
	if item := sessions[id]; item != nil {
		item.PingExpensive = false
		item.PingMissStreak = 0
	}
	mu.Unlock()
	err := pingSession(snap, maxTokens)
	if err == nil {
		// 立即保活 is the user's call: it rewrites the cache if it was cold,
		// and the schedule resumes from here.
		mu.Lock()
		if item := sessions[id]; item != nil && !item.ColdAt.IsZero() {
			item.ColdAt = time.Time{}
			sessionsDirty = true
		}
		mu.Unlock()
	}
	recordSessionPing(id, time.Now(), err)
	mu.Lock()
	lastPingAt = time.Now()
	if err != nil {
		lastErr = err.Error()
	} else {
		lastErr = ""
	}
	mu.Unlock()
	return err
}

func currentStatus() statusPage {
	mu.Lock()
	now := time.Now()
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	page := statusPage{
		IntervalMin:       cfg.IntervalMinutes,
		MaxTokens:         cfg.MaxTokens,
		MaxSessions:       cfg.MaxSessions,
		IdleEvictMin:      cfg.IdleEvictMinutes,
		RetentionHours:    cfg.SessionRetentionHours,
		LastPingAt:        lastPingAt,
		LastPingError:     lastErr,
		LoopStartedAt:     loopStartedAt,
		Now:               now,
		SubagentSkipped:   subagentSkipped,
		LastSubagentKind:  lastSubagentKind,
		LastSubagentAt:    lastSubagentAt,
		LastSubagentLabel: lastSubagentLabel,
	}
	mu.Unlock()
	page.Budget = currentBudget(now)
	page.QuotaLog = listQuotaSamples()
	page.Version = pluginVersion
	page.Sessions = listSessions()
	for _, item := range page.Sessions {
		if !item.Enabled {
			continue
		}
		page.EnabledCount++
		next := sessionNextPingAt(item.LastSeen, item.LastPingAt, now, interval)
		if next.IsZero() {
			continue
		}
		if page.NextPingAt.IsZero() || next.Before(page.NextPingAt) {
			page.NextPingAt = next
		}
	}
	return page
}

func hostLog(message string) error {
	_, err := callHost(pluginabi.MethodHostLog, map[string]string{"message": message})
	return err
}

func callHost(method string, payload any) (json.RawMessage, error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", method, err)
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	var response C.cliproxy_buffer
	var requestPtr *C.uint8_t
	if len(rawPayload) > 0 {
		cPayload := C.CBytes(rawPayload)
		if cPayload == nil {
			return nil, fmt.Errorf("allocate %s", method)
		}
		defer C.free(cPayload)
		requestPtr = (*C.uint8_t)(cPayload)
	}
	code := C.call_host_api(cMethod, requestPtr, C.size_t(len(rawPayload)), &response)
	var rawResponse []byte
	if response.ptr != nil && response.len > 0 {
		rawResponse = C.GoBytes(response.ptr, C.int(response.len))
	}
	if response.ptr != nil {
		C.free_host_buffer(response.ptr, response.len)
	}
	if len(rawResponse) == 0 {
		return nil, fmt.Errorf("%s returned empty, code=%d", method, int(code))
	}
	var env envelope
	if err := json.Unmarshal(rawResponse, &env); err != nil {
		return nil, fmt.Errorf("decode %s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
		}
		return nil, fmt.Errorf("%s failed", method)
	}
	if code != 0 {
		return nil, fmt.Errorf("%s code=%d", method, int(code))
	}
	return append(json.RawMessage(nil), env.Result...), nil
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}

func cloneHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	cloned := make(http.Header, len(headers))
	for key, values := range headers {
		cloned[key] = append([]string(nil), values...)
	}
	return cloned
}

// clearCacheRebuild ends the "rebuilding" chip once a real turn reads the
// cache on the new account; before, only a keepalive hit cleared it, so a
// session with keepalive off kept the chip forever.
func clearCacheRebuild(id string) {
	mu.Lock()
	defer mu.Unlock()
	if item := sessions[id]; item != nil && !item.CacheRebuildAt.IsZero() {
		item.CacheRebuildAt = time.Time{}
		sessionsDirty = true
	}
}
