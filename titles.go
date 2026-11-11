package main

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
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
	if err := json.Unmarshal(raw, &req); err != nil || !isTitleRequest(req.OriginalRequest) {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	sid := claudeSessionID(req.RequestHeaders, req.OriginalRequest)
	if sid == "" {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	var text strings.Builder
	gjson.GetBytes(req.Body, "content").ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").String() == "text" {
			text.WriteString(block.Get("text").String())
		}
		return true
	})
	applyAITitle(sid, parseTitleText(text.String()), time.Now())
	return okEnvelope(pluginapi.ResponseInterceptResponse{})
}

func startTitleCapture(requestID string, headers map[string][]string, original []byte) {
	if requestID == "" || !isTitleRequest(original) {
		return
	}
	sid := claudeSessionID(headers, original)
	if sid == "" {
		return
	}
	now := time.Now()
	titleMu.Lock()
	defer titleMu.Unlock()
	for id, c := range titleCaptures {
		if now.Sub(c.started) > titleCaptureTTL {
			delete(titleCaptures, id)
		}
	}
	titleCaptures[requestID] = &titleCapture{sid: sid, started: now}
}

// feedTitleChunk appends text deltas from Anthropic SSE events and applies
// the title on message_stop.
func feedTitleChunk(requestID string, body []byte) {
	done := false
	var add strings.Builder
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		switch gjson.Get(data, "type").String() {
		case "content_block_delta":
			if gjson.Get(data, "delta.type").String() == "text_delta" {
				add.WriteString(gjson.Get(data, "delta.text").String())
			}
		case "message_stop":
			done = true
		}
	}
	titleMu.Lock()
	capture := titleCaptures[requestID]
	if capture == nil {
		titleMu.Unlock()
		return
	}
	if capture.text.Len() < titleCaptureLimit {
		capture.text.WriteString(add.String())
	}
	var sid, text string
	if done {
		sid, text = capture.sid, capture.text.String()
		delete(titleCaptures, requestID)
	}
	titleMu.Unlock()
	if done {
		applyAITitle(sid, parseTitleText(text), time.Now())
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
