# Changelog

## 0.13.0 (2026-12-09)

- The session list survives CPA restarts. Sessions and their request snapshots are saved in `claude-cache-keepalive.sessions/` (an index plus one gzip body per session, 0700/0600, no client credentials) every 30 seconds and on shutdown; a body is rewritten only when it changes.
- New `session_retention_hours` (default 72): any session, checked or not, is dropped this long after its last request. `max_sessions` default 8 → 30 (cap 100); `idle_evict_minutes` default 180 → 0.
- Cold restore: a checked session whose cache likely expired during the restart is not pinged automatically (that would rewrite the whole cache); it resumes after the next real turn, or a manual ping. The status page shows 「重启期间缓存已过期」.
- Compact-off and paused-after-expensive-ping state are kept across restarts.
- Fix: one-line requests without a session id (Keep Rolling "hi", account tests) sent to different accounts were merged into one row and shown as 「已迁移自 X · 缓存重建中」 with an account the key never used. The content key now includes the account, the migration chip needs a real session id, and these rows sit under a new 探测 filter. Display only: pings always used the latest account.
- The migration chip names both accounts and also clears when a real turn reads the cache, not only on a keepalive hit.
- Sessions owned by an account CPA no longer lists lose their owner and stop pinging.

## 0.12.3 (2026-12-01)

- Fix: sessions without a Claude Code title showed Claude Code's own wrappers as their name, such as `<local-command-caveat>The command below wa…`, `The following is the user's CLAU…` or `This session is being continued from a pre…`. Claude Code names a session only once, so a session continued after a compact, resumed in a new process, or opened with a slash command never gets a naming reply. The fallback name now skips local command records (`local-command-caveat`, `command-name`/`command-message`/`command-args`, `local-command-stdout`/`stderr`), injected CLAUDE.md blocks and compact continuation text, and looks through up to 60 user turns for the first text you typed. A continued session with nothing typed since shows `续接：` plus the first line under "Primary Request and Intent" in the summary; a session that only ran a slash command shows the command, such as `/model`.
- A wrapper name saved by an older build is replaced on the next turn, even right after a compact.

## 0.12.2 (2026-11-28)

- Account emails show again behind Cloudflare. The management view is now sent as `text/plain` (the page still parses it as HTML), so Cloudflare's email obfuscation no longer turns every address into `[email protected]`.

## 0.12.1 (2026-11-28)

- The status page reuses the Management Key the CPA panel remembers on the same site (`cli-proxy-auth`, both the current `enc::v2` and the older `enc::v1` storage). Opened inside the panel after logging in with "remember password", it needs no prompt.
- A key typed by hand is saved in this browser (`localStorage`), so it is asked for once, not on every reload. A rejected key is cleared and the prompt says why; a CPA failed-login ban is shown as such.
- The page sends no management request until it has a key. Before, an open page without a key sent a failing request every 15 seconds, and CPA counts each one toward its five-failures, 30-minute ban.

## 0.12.0 (2026-11-28)

Merge of YHonc/cpa-cache-keep 0.11.0 (the fork the official plugin store lists) into our 0.9.5 line. Our architecture stays: keepalive through `host.model.execute` with the session's account pinned, multi-account ledgers, diagnostics and per-session usage. From YHonc we take the security model and a few request-parsing improvements, not the HTTP replay path.

- Security (store audit router-for-me/CLIProxyAPI-Plugins-Store#345): the public resource page `/v0/resource/plugins/claude-cache-keepalive/status` is now a static shell with no session data, and its query string is ignored. Before this, anyone who could reach the CPA port could read the session list and change state with GET parameters, guarded only by a header a script can set.
- The page loads its data from `GET /v0/management/plugins/claude-cache-keepalive/view` and sends every action as `POST /v0/management/plugins/claude-cache-keepalive/actions` with `{"params":{...}}`. CPA checks the Management Key on both routes before the plugin sees them; unknown parameters are refused. Inside the CPA panel the plugin-host proxy carries the session; opened directly, the page asks for the Management Key and keeps it only in memory.
- Cache TTL is read from structured `cache_control` blocks only (from YHonc): a quoted example in a prompt no longer counts, and requests mixing 1h and 5m show as `mixed`.
- Session ids: Claude Code's `X-Claude-Code-Session-Id` and `metadata.session_id` still win; `Session_id` / `X-Session-Id` / `X-Codex-Session-Id` headers and the `session_id` inside a JSON `metadata.user_id` are now used as fallbacks (from YHonc), so fewer sessions fall back to the content hash.
- Model names containing claude/opus/sonnet/haiku/fable count as Claude upstream even when the target format says otherwise (from YHonc).
- Responses-API (`input`) bodies get a fallback name from their first user text (from YHonc). They are still not keepalive candidates.
- Not taken from YHonc: replaying captured requests over HTTP, saving request snapshots (with client credentials) to `claude-cache-keepalive.sessions.json`, the single-account static UI, and the 16-session default (stays 8).
- Five-platform release workflow, packager and native ABI check from YHonc, adapted to the new routes.

## 0.9.5 (2026-11-21)

Observation build: diagnostics for missing session titles, and per-session token usage. Built against the CLIProxyAPI **v8.0.80** plugin SDK (still registers plugin schema 5, so it loads on any v8 host that accepts schema 5).

- Status page section 「诊断」: the last 50 Claude requests and title replies the plugin saw. Each request records User-Agent, `X-App`, whether `X-Claude-Code-Session-Id` and `metadata.user_id` carry a session id, which key the session got (`sid` or content hash), whether it is Claude Code's title request (or another title-like prompt), compact detection (summary / continuation / continuation hidden past the 8000-char scan), subagent or helper class, model, message/tool/cache_control counts, cache TTL, relevant `anthropic-beta` flags, any `x-claude-code-request-class` / `auxiliary-type` / `agent-type` headers, and a 40-character prompt preview. Each title reply records how it ended (applied / parsed empty / no text / no sid / no `message_stop`) and the SSE event, delta and content-block types seen. Nothing secret and no prompt body is stored. Title handling itself is unchanged.
- New config `diag_log` (default true): also writes one `claude-cache-keepalive diag:` line per entry to the CPA log. The 「诊断」 section has a switch; the choice is saved in the settings file.
- Session rows show a second line: context in use (input + cache read + cache write of the latest main-thread turn) against the model's window, input, output, cache read and cache write tokens with their share, and Claude Code's working directory. Totals come from CPA's own `SessionID` on each usage record (`claude:<sid>`; subagents `claude:<sid>:agent:<id>` roll into their session and are counted separately in the tooltip). Keepalive pings are excluded. On v8.0.80 hosts the tooltip also shows 5m / 1h cache writes. Saved to `claude-cache-keepalive.usage.json` next to the settings file (at most 500 sessions, 30 days).
- Fix: weighted quota units subtracted cache tokens from `input_tokens` a second time; CPA's `InputTokens` already excludes cache reads and writes.
- Fix: a full cache miss could be counted as a cache read, because CPA fills `CachedTokens` with the cache write when nothing was read. `CachedTokens` is now only a fallback when neither split field is set.
- Keepalive replies now keep raw `input_tokens`, matching CPA usage records.

## 0.9.4 (2026-11-11)

- Keepalive now turns itself off the moment a session is compacted. When Claude Code's `/compact` (or auto-compact) summary request passes through CPA, that session's keepalive switches off and the status page shows "压缩后已自动关闭". No later message is needed, so "compact now, come back in a few hours" works. The summary request does not replace the keepalive snapshot. Turning keepalive back on afterwards sticks until the next compaction.
- The quota guard now also spots the compact summary prompt when long reminder blocks come before it in the same turn.
- Replaces the 0.9.3 rule, which waited for the first turn after a compact and so never fired when you compacted and stopped.

## 0.9.3 (2026-11-11)

- Keepalive now turns itself off when a session is compacted (`/compact` or auto-compact). The first turn that continues from a new compact summary switches that session's keepalive off and the status page shows "压缩后已自动关闭". Later turns on the same summary leave it alone, so turning keepalive back on after a compact sticks until the next compaction. A session first seen after its compaction (for example after a CPA restart) is not touched.

## 0.9.2 (2026-11-11)

- Fix: session titles were lost on every CPA restart. Claude Code names a session only once, at its start, so long-running sessions that kept going after a restart never got a title back. Claude Code's title and your own name for a session are now saved to `claude-cache-keepalive.titles.json` next to the settings file (at most 500 sessions, dropped after 30 days unseen) and restored when the session shows up again.
- Fix: when a session has no title, its fallback name skipped nothing and showed Claude Code's `<system-reminder>` blocks ("<system-reminder> Attribution for git comm…"). The fallback now skips those blocks and uses the first text you typed.

## 0.9.1 (2026-11-10)

- Fix: an account that started serving after plugin start (for example a credential that was disabled at startup and enabled later) showed as `#<auth_index>` instead of its email. The status page now re-reads account names from CPA when one is missing, at most every 30s, and only names accounts that already have a card.

## 0.9.0 (2026-11-09)

Multi-account release. Needs a CPA host at plugin schema 5 or newer; account steering also needs `host.routing.set_session_policy` (CLIProxyAPI a5eb0948 or later on the 7iook fork).

- Per-account quota ledgers: every Claude credential gets its own 5h/7d utilization, stop line, guard mode and auto-keepalive switch. Usage CPA reports without an account goes to an "unowned" card.
- Sessions are owned by the credential CPA actually selected (`selected_auth_id` / index metadata), not guessed.
- Guard modes per account: `block` (default), `migrate`, `off`. At the stop line CPA sends new sessions to another account; `block` keeps chats already on the account there and returns 429 until the reset; `migrate` also rebinds them. `/compact` is never blocked.
- Keepalive goes through `host.model.execute` with the session's `auth_id` pinned. The HTTP replay path and `messages_url` are gone (the key still parses). Upstream errors are shown unchanged.
- Settings file v2 with defaults and per-account overrides. A v1 file migrates once (auto-keepalive stays on) and is kept as `.v1.bak`. Fresh installs start with auto-keepalive off.
- New status page: account cards (at-line first, exhausted collapsed), bulk on/off with undo, per-account and default settings, ping hit/miss counts, theme follows the CPA panel. All writes are POST.
- Claude Code session titles are read from the naming reply on the response stream and shown as the row name. The naming request no longer replaces the session snapshot.
- Reads only `setup_token_quota` from auth JSON; nothing else is kept or logged.

## 0.8.12

- Show 7-day quota on the status page and acknowledge LINUX DO.
## YHonc 0.11.0 (upstream, merged above)

- `/status` 改为固定静态资源，完全移除会话数据注入和基于 GET 查询参数的状态变更。
- 状态查询迁移至认证的 GET management API，所有操作迁移至认证的 POST management API。
- OMC 使用已登录的 plugin-host 代理；原生页面通过仅保存在内存中的 Management Key 连接。
- 认证失败停止自动轮询，避免重复错误请求。
- 增加五平台原生构建、测试、动态库加载和统一 Release 打包流程。
- 修复商店审核 #345 提出的资源路由与发布平台问题，采用新版本重新提交。

