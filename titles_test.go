package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func titleBody() []byte {
	return []byte(`{"model":"claude-haiku-5-5","max_tokens":64,"stream":true,"system":[{"type":"text","text":"` + titlePromptMarker + `. Reply with a short title."}],"messages":[{"role":"user","content":"帮我看看新版本和本机版本差多少"}]}`)
}

func sidHeaders(sid string) http.Header {
	return http.Header{"X-Claude-Code-Session-Id": {sid}}
}

func streamCall(t *testing.T, req pluginapi.StreamChunkInterceptRequest) {
	t.Helper()
	raw, _ := json.Marshal(req)
	if _, err := handleStreamChunk(raw); err != nil {
		t.Fatal(err)
	}
}

func sse(events ...string) []byte {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("event: x\ndata: " + e + "\n\n")
	}
	return []byte(b.String())
}

func delta(text string) string {
	raw, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text}})
	return string(raw)
}

func mainTurn(sid, text string) {
	upsertSession("claude-opus-5", "claude", "claude", sidHeaders(sid), claudeBody(text, "sys"))
}

func TestTitleStreamSetsAITitle(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mainTurn("sid-1", "帮我看看新版本和本机版本差多少")
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "r1", ChunkIndex: pluginapi.StreamChunkHeaderInitIndex, RequestHeaders: sidHeaders("sid-1"), OriginalRequest: titleBody()})
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "r1", ChunkIndex: 0, Body: sse(delta("新版本与"))})
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "r1", ChunkIndex: 1, Body: sse(delta("本机版本差距"), `{"type":"message_stop"}`)})
	item := listSessions()[0]
	if item.AITitle != "新版本与本机版本差距" {
		t.Fatalf("title=%q", item.AITitle)
	}
	html := renderStatusHTML()
	if !strings.Contains(html, "新版本与本机版本差距") || !strings.Contains(html, "Claude Code 生成的标题") {
		t.Fatal("page should show the AI title")
	}
	if len(titleCaptures) != 0 {
		t.Fatal("capture should be dropped after message_stop")
	}
}

func TestTitleRequestDoesNotReplaceSnapshot(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mainTurn("sid-2", "主对话第一句")
	upsertSession("claude-haiku-5-5", "claude", "claude", sidHeaders("sid-2"), titleBody())
	items := listSessions()
	if len(items) != 1 || items[0].Model != "claude-opus-5" || strings.Contains(string(items[0].Body), titlePromptMarker) {
		t.Fatalf("title request must not overwrite the snapshot: %+v", items)
	}
}

func TestTitleBeforeSessionIsKeptPending(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "r2", ChunkIndex: pluginapi.StreamChunkHeaderInitIndex, RequestHeaders: sidHeaders("sid-3"), OriginalRequest: titleBody()})
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "r2", ChunkIndex: 0, Body: sse(delta(`{"title": "修复登录"}`), `{"type":"message_stop"}`)})
	mainTurn("sid-3", "登录报错")
	if got := listSessions()[0].AITitle; got != "修复登录" {
		t.Fatalf("pending title not applied: %q", got)
	}
}

func TestCustomNameBeatsAITitleAndClearingFallsBack(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mainTurn("sid-4", "第一句")
	applyAITitle("sid-4", "AI 标题", time.Now())
	id := listSessions()[0].ID
	renameSession(id, "我的名字")
	if title, src := listSessions()[0].displayTitle(); title != "我的名字" || src != "custom" {
		t.Fatalf("custom=%q %s", title, src)
	}
	renameSession(id, "")
	if title, src := listSessions()[0].displayTitle(); title != "AI 标题" || src != "ai" {
		t.Fatalf("cleared=%q %s", title, src)
	}
}

func TestUnwatchedChunksAreIgnored(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mainTurn("sid-5", "普通对话")
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "main", ChunkIndex: pluginapi.StreamChunkHeaderInitIndex, RequestHeaders: sidHeaders("sid-5"), OriginalRequest: claudeBody("普通对话", "sys")})
	streamCall(t, pluginapi.StreamChunkInterceptRequest{RequestID: "main", ChunkIndex: 0, Body: sse(delta("不是标题"), `{"type":"message_stop"}`)})
	if got := listSessions()[0].AITitle; got != "" {
		t.Fatalf("normal replies must not become titles: %q", got)
	}
}

func TestNonStreamTitleResponse(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mainTurn("sid-6", "第一句")
	raw, _ := json.Marshal(pluginapi.ResponseInterceptRequest{RequestHeaders: sidHeaders("sid-6"), OriginalRequest: titleBody(), Body: []byte(`{"content":[{"type":"text","text":"\"整理发布流程\"\n"}]}`)})
	if _, err := handleResponseAfter(raw); err != nil {
		t.Fatal(err)
	}
	if got := listSessions()[0].AITitle; got != "整理发布流程" {
		t.Fatalf("title=%q", got)
	}
}

func TestRegistrationDeclaresResponseInterceptorsAtSchema5(t *testing.T) {
	reg := pluginRegistration()
	raw, _ := json.Marshal(reg)
	for _, want := range []string{`"schema_version":5`, `"response_stream_interceptor":true`, `"response_interceptor":true`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("registration missing %s: %s", want, raw)
		}
	}
}
