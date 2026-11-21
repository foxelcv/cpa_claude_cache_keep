package main

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// Claude Code names a session with a separate small-model request that
// carries the same X-Claude-Code-Session-Id. The plugin reads the reply on its
// way back to the client and never changes it.
const titlePromptMarker = "You are naming a coding session"

const (
	titleCaptureTTL   = 2 * time.Minute
	titleCaptureLimit = 4096
	titleMaxRunes     = 42
)

type titleCapture struct {
	sid     string
	text    strings.Builder
	started time.Time
	// 0.9.5 diagnostics: SSE event/delta/block types seen, and whether this
	// is only a title-like request watched for the 诊断 log (never applied).
	types    typeSet
	diagOnly bool
}

var (
	titleMu       sync.Mutex
	titleCaptures = map[string]*titleCapture{}
	// pendingTitles holds titles that arrived before the session's first
	// main turn was recorded.
	pendingTitles = map[string]pendingTitle{}
)

type pendingTitle struct {
	title string
	at    time.Time
}

func isTitleRequest(body []byte) bool {
	return len(body) > 0 && strings.Contains(string(body), titlePromptMarker)
}

func handleStreamChunk(raw []byte) ([]byte, error) {
	// Fast path: most chunks belong to requests we do not watch, so read
	// only the two fields needed before decoding anything else.
	index := gjson.GetBytes(raw, "ChunkIndex").Int()
	requestID := gjson.GetBytes(raw, "RequestID").String()
	if index != pluginapi.StreamChunkHeaderInitIndex {
		titleMu.Lock()
		capture := titleCaptures[requestID]
		titleMu.Unlock()
		if capture == nil {
			return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
		}
	}
	var req pluginapi.StreamChunkInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		startTitleCapture(req.RequestID, req.RequestHeaders, req.OriginalRequest)
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	feedTitleChunk(req.RequestID, req.Body)
	return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
}

func handleResponseAfter(raw []byte) ([]byte, error) {
	var req pluginapi.ResponseInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	title := isTitleRequest(req.OriginalRequest)
	if !title && !looksLikeOtherTitlePrompt(req.OriginalRequest) {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	sid := claudeSessionID(req.RequestHeaders, req.OriginalRequest)
	var text strings.Builder
	var types typeSet
	gjson.GetBytes(req.Body, "content").ForEach(func(_, block gjson.Result) bool {
		types.add("block:" + block.Get("type").String())
		if block.Get("type").String() == "text" {
			text.WriteString(block.Get("text").String())
		}
		return true
	})
	if !gjson.GetBytes(req.Body, "content").Exists() {
		types.add("no-content")
	}
	parsed := parseTitleText(text.String())
	if !req.Stream {
		// Streamed replies are diagnosed by the chunk interceptor.
		diagTitleResult("response", !title, sid, req.RequestID, text.String(), parsed, types.seen)
	}
	if title && sid != "" {
		applyAITitle(sid, parsed, time.Now())
	}
	return okEnvelope(pluginapi.ResponseInterceptResponse{})
}

func startTitleCapture(requestID string, headers map[string][]string, original []byte) {
	if requestID == "" {
		return
	}
	title := isTitleRequest(original)
	if !title && !looksLikeOtherTitlePrompt(original) {
		return
	}
	sid := claudeSessionID(headers, original)
	now := time.Now()
	var expired []*titleCapture
	titleMu.Lock()
	for id, c := range titleCaptures {
		if now.Sub(c.started) > titleCaptureTTL {
			expired = append(expired, c)
			delete(titleCaptures, id)
		}
	}
	// A title request without a session id is still watched so the
	// diagnostics can say why no title was applied.
	titleCaptures[requestID] = &titleCapture{sid: sid, started: now, diagOnly: !title}
	titleMu.Unlock()
	for _, c := range expired {
		diagTitleResult("stream(expired, no message_stop)", c.diagOnly, c.sid, "", c.text.String(), parseTitleText(c.text.String()), c.types.seen)
	}
}

// feedTitleChunk appends text deltas from Anthropic SSE events and applies
// the title on message_stop.
func feedTitleChunk(requestID string, body []byte) {
	done := false
	var add strings.Builder
	var seen typeSet
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		ev := gjson.Get(data, "type").String()
		if ev != "" {
			seen.add("event:" + ev)
		}
		switch ev {
		case "content_block_start":
			seen.add("block:" + gjson.Get(data, "content_block.type").String())
		case "content_block_delta":
			seen.add("delta:" + gjson.Get(data, "delta.type").String())
			if gjson.Get(data, "delta.type").String() == "text_delta" {
				add.WriteString(gjson.Get(data, "delta.text").String())
			}
		case "message_stop":
			done = true
		case "message_start", "message_delta", "content_block_stop", "ping":
		default:
			seen.add("event:" + ev)
		}
	}
	titleMu.Lock()
	capture := titleCaptures[requestID]
	if capture == nil {
		titleMu.Unlock()
		return
	}
	for _, t := range seen.seen {
		capture.types.add(t)
	}
	if capture.text.Len() < titleCaptureLimit {
		capture.text.WriteString(add.String())
	}
	var sid, text string
	var types []string
	diagOnly := capture.diagOnly
	if done {
		sid, text, types = capture.sid, capture.text.String(), append([]string(nil), capture.types.seen...)
		delete(titleCaptures, requestID)
	}
	titleMu.Unlock()
	if done {
		parsed := parseTitleText(text)
		diagTitleResult("stream", diagOnly, sid, requestID, text, parsed, types)
		if !diagOnly {
			applyAITitle(sid, parsed, time.Now())
		}
	}
}

// parseTitleText accepts a bare title or a small JSON object with a title
// field, and drops wrapping quotes.
func parseTitleText(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```json")
		text = strings.TrimPrefix(text, "```")
		text = strings.TrimSuffix(strings.TrimSpace(text), "```")
		text = strings.TrimSpace(text)
	}
	if strings.HasPrefix(text, "{") {
		if t := gjson.Get(text, "title"); t.Exists() {
			text = t.String()
		}
	}
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	text = strings.Trim(strings.TrimSpace(text), "\"'“”「」")
	return truncateRunes(sanitizeSessionName(text), titleMaxRunes)
}

func applyAITitle(sid, title string, now time.Time) {
	if sid == "" || title == "" {
		return
	}
	id := sidSessionKey(sid)
	mu.Lock()
	changed := rememberTitleLocked(id, &title, nil, now)
	if item, ok := sessions[id]; ok {
		item.AITitle = title
	} else {
		for key, p := range pendingTitles {
			if now.Sub(p.at) > titleCaptureTTL*15 {
				delete(pendingTitles, key)
			}
		}
		pendingTitles[id] = pendingTitle{title: title, at: now}
	}
	mu.Unlock()
	if changed {
		writeSavedTitles()
	}
}

// takePendingTitleLocked returns a title that arrived before the session.
// Callers hold mu.
func takePendingTitleLocked(id string) string {
	p, ok := pendingTitles[id]
	if !ok {
		return ""
	}
	delete(pendingTitles, id)
	return p.title
}

// displayTitle is what the page shows: a custom name, then Claude Code's
// own title, then the first user line.
func (s session) displayTitle() (string, string) {
	switch {
	case s.CustomLabel:
		return s.Label, "custom"
	case s.AITitle != "":
		return s.AITitle, "ai"
	default:
		return s.Label, "first"
	}
}
