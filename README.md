# CPA Claude cache keepalive / CPA Claude 缓存保活

[English](#english) · [中文](#中文)

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that remembers Claude chats going through CPA and, every 50 minutes, replays each checked session with `max_tokens=1` so Anthropic’s 1-hour prompt cache TTL stays warm.

[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 插件：记住走 CPA 的 Claude 对话，每隔 50 分钟把已勾选会话原样重发，并把 `max_tokens` 卡成 1，用来刷新 Anthropic prompt cache 的 1 小时 TTL。

Current version **0.9.0**. / 当前版本 **0.9.0**。 See / 见 [CHANGELOG.md](CHANGELOG.md).

[![LINUX DO](https://img.shields.io/badge/LINUX%20DO-community-ff6b35)](https://linux.do)

This project acknowledges the [LINUX DO](https://linux.do) community. / 本项目链接认可 [LINUX DO](https://linux.do) 社区。

---

## English

Claude upstream only. Codex / GPT / Gemini / Grok are skipped. Requests without `max_tokens` (usually `/v1/messages/count_tokens`) are not added to the keepalive list.

Since 0.9.0 keepalive goes through `host.model.execute` with the session's own credential pinned (`auth_id`), so a ping always lands on the account that holds the cache. There is no HTTP fallback; if the host refuses, the error is shown as-is. `messages_url` is still parsed but ignored.

Multi-account: every Claude credential in CPA gets its own card with its own 5h/7d quota, stop line, guard mode and auto-keepalive switch. Account defaults apply to every card that has no override.

A successful keepalive is a real Messages completion that **reads** the cached prefix. That cache read refreshes the TTL. `max_tokens=1` is the cheap way to force a completion without a long reply. `count_tokens` does not refresh the cache. Official `max_tokens: 0` prefill exists, but it is rejected when thinking is on, so this plugin keeps `max_tokens=1`.

### What it does

- Remembers up to `max_sessions` chats (default 30, cap 100) across all accounts, grouped under the account CPA actually picked. With `X-Claude-Code-Session-Id`, `/compact` stays the same row. Without that header it keys on model + first user message + system + the account, so the same one-line probe sent to two accounts is two rows, never a migration; compact may show up as a new row and is not merged into another chat
- The Claude Code session title (the `claude-haiku` naming reply) is read from the response stream and shown as the row name; a custom name still wins
- New chats default to keepalive off, and on a fresh install each account's auto-keepalive is off too; settings migrated from 0.8.x keep it on. Check a session on the status page to keep it. From the last real chat request, each checked session is POSTed back to local `/v1/messages` every 50 minutes (`max_tokens=1`, `stream=false`). Thinking / effort are left as-is so the cache key does not change
- Status page: toggle, rename, forget, **Ping now** (replays that session immediately, even if the timer is still running), the 5-hour stop percent, and 5h / 7d utilization from upstream headers
- Claude Code Task / Agent subagents are not kept alive (`X-Claude-Code-Agent-Id`, `cc_is_subagent=true` in system)
- Guard modes per account: `block` (default) keeps chats already on the account there and blocks them until the reset, while CPA sends new sessions to another account; `migrate` also moves bound sessions to another account (the cache is lost); `off` never steers. Steering needs a CPA with `host.routing.set_session_policy`; without it only the local block works
- After a 5-hour stop, **chat stays blocked** until utilization **actually** reaches the stop line (default 95%). A cache-miss rewrite is not used to predict the next turn. `/compact` still goes through. Status page can turn this local block off. If chat and keepalive are both paused and no Reset time is known, one probe chat is allowed so the window cannot deadlock

Unchecked sessions still update their snapshot on new messages. Every session, checked or not, is kept for `session_retention_hours` (default 72) after its last request, then dropped. `idle_evict_minutes` (default 0, off) can drop unchecked ones sooner. Over the cap, unchecked one-line probes go first, then other unchecked chats, then the least-recent. One-line requests without a session id (Keep Rolling, account tests) are listed under the 探测 filter, not under 全部.

The session list (with each request snapshot, gzip, minus `Authorization`, `X-Api-Key`, `Cookie` and hop-by-hop headers) is saved in `claude-cache-keepalive.sessions/` (mode 0700, files 0600) every 30 seconds and on shutdown, and restored on start. It holds conversation text, so it is not covered by the `claude-cache-keepalive.*.json` backup glob. A checked session whose cache has likely expired during the restart (older than its TTL minus 2 minutes) restores as cold: it is not pinged automatically until the next real turn, or a manual ping. Compact-off and paused state are kept. Restarting CPA clears the 5-hour usage window; accounts reseed from CPA's saved quota snapshot. Status-page settings (defaults and per-account overrides) are written to `claude-cache-keepalive.settings.json` (v2) and survive restart. A 0.8.x v1 file is migrated once and kept as `.v1.bak`.

Requires a CPA host at plugin schema 5 or newer; account steering also needs `host.routing.set_session_policy`.

### Build

Needs Go **1.26.10+** (CLIProxyAPI v8 SDK, v8.0.80) and CGO (Linux: `gcc`; macOS: Xcode CLI tools). Must be **`-buildmode=c-shared`**, not `-buildmode=plugin`.

```bash
make test
make build
```

Output: `dist/<goos>/<goarch>/claude-cache-keepalive.so` (`.dylib` on macOS).

On a host without a local Go 1.26 toolchain, Docker works:

```bash
docker run --rm -e CGO_ENABLED=1 -v "$PWD":/src -w /src golang:1.26 \
  bash -c 'go test ./... && go build -buildvcs=false -buildmode=c-shared -o dist/linux/amd64/claude-cache-keepalive.so .'
```

### Install

The file name must be `claude-cache-keepalive`:

```text
~/.cli-proxy-api/plugins/linux/amd64/claude-cache-keepalive.so
~/.cli-proxy-api/plugins/darwin/arm64/claude-cache-keepalive.dylib
```

`config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    claude-cache-keepalive:
      enabled: true
      interval_minutes: 50
      max_tokens: 1
      max_sessions: 30
      session_retention_hours: 72
      idle_evict_minutes: 0
      window_minutes: 300
      stop_percent: 95
      five_hour_budget: 0
      guard_chat: true
```

`plugins.enabled` must be `true`. Restart CPA, or hot-reload via the management API. `X-CPA-SUPPORT-PLUGIN: 1` on the management response means the binary has plugin support.

The management UI can flip this plugin back to `enabled: false`. Check that before a restart.

### Claude Code

`~/.claude/settings.json`:

```json
{
  "promptCacheTtl": "1h",
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:8317",
    "ANTHROPIC_AUTH_TOKEN": "<CPA gateway key>",
    "CLAUDE_CODE_ATTRIBUTION_HEADER": "0"
  }
}
```

Use `127.0.0.1` for the gateway. Cursor Gateway rejects non-loopback `http://` with `must use https (or http on loopback)`. CPA’s default port is `8317`.

A session appears on the status page after a real chat. The first keepalive is about 50 minutes after that, unless you click **Ping now**.

Status page:

```text
/v0/resource/plugins/claude-cache-keepalive/status
```

Since 0.12.0 that address is only a static shell with no session data. The page reads `GET /v0/management/plugins/claude-cache-keepalive/view` and sends actions as `POST /v0/management/plugins/claude-cache-keepalive/actions`, both behind CPA's Management Key. The page reuses the Management Key the CPA panel remembers on the same site; otherwise it asks once and saves the key in this browser.

### 5-hour quota

The plugin never probes Anthropic for quota. It only reads response headers that already came back: `Anthropic-Ratelimit-Unified-5h-Utilization`, `Status`, and `Reset`. The top **7 天已用** card uses the matching `7d` headers.

- Default: CPA chat is locally 429’d only when utilization **is already** at **95%**, and stays blocked until util drops or `Reset`. Status page has an on/off for this guard
- Status page can change “stop chat at x%” (60–99). That value is stored in `claude-cache-keepalive.settings.json`. When a Reset time is known, it is shown on the 5-hour card
- After Reset, local utilization is cleared. The top card may show `—` until the next Anthropic response brings a new header. The quota table still lists the last samples
- Keepalive keeps using the slice after the stop line (1 token + cache read)
- At 100% / `rejected`, keepalive pauses too. If both are paused and Reset is unknown, one chat probe is allowed
- `/compact` (Claude Code summary prompt, compact continuation, `context_management` compact edits, or `Anthropic-Beta` containing `compact-2026`) is not quota-blocked. Talking about `/compact` is still a normal chat

The **Quota log** on the status page keeps 5 rows: cache read/write, 5h/7d headers, and raw values. Almost every 429 you see is local to CPA; an in-flight request cannot be stopped.

`five_hour_budget` is only a fallback when utilization headers are missing.

Cache misses are usually a **prefix change**, not a missing 1-token output: `currentDate`, tool schemas, skills/MCP reminders, effort/thinking, or mixed 5m/1h breakpoints will rewrite the whole prefix. A single expensive keepalive miss keeps pinging so that paid 1h rewrite can refresh; two consecutive expensive misses pause that session.

### Config

| Field | Default | Meaning |
|------|---------|---------|
| `interval_minutes` | 50 | Keepalive interval |
| `max_tokens` | 1 | Keepalive output cap |
| `max_sessions` | 30 | Max remembered chats (cap 100) |
| `session_retention_hours` | 72 | Keep any chat this long after its last request, across restarts; `0` keeps until the cap |
| `idle_evict_minutes` | 0 | Drop unchecked chats sooner when this idle; `0` disables |
| `window_minutes` | 300 | Usage window (~Claude 5-hour rolling limit) |
| `stop_percent` | 95 | Stop CPA chat at this 5h percent. Editable on the status page |
| `reserve_percent` | 5 | Slice left after the stop line. Overridden if `stop_percent` is set |
| `five_hour_budget` | 0 | Weighted fallback with no 5h headers; `0` trusts headers only |
| `guard_chat` | true | Intercept new Claude chats after the stop line |
| `guard_chat` → status page | | The status page sets a guard mode per account (`block` / `migrate` / `off`); `guard_chat: false` maps to `off` |
| `diag_log` | true | Write a `claude-cache-keepalive diag:` log line per request / title reply (see 「诊断」 on the status page). The page switch overrides it |
| `messages_url` | | Deprecated since 0.9.0, ignored |

### How to tell it works

On the keepalive response, or the status-page **Cache** column:

- Large `cache_read_input_tokens`, `cache_creation_input_tokens` near 0 → hit, TTL refreshed
- Sudden large `cache_creation` → prefix changed; do not keep empty-pinging that snapshot

If upstream TTL is still 5 minutes, a 50-minute ping is too late. Set `promptCacheTtl: "1h"` in Claude Code and let CPA forward `anthropic-beta` unchanged.

---

## 中文

只处理 Claude 上游。Codex / GPT / Gemini / Grok 会跳过。没有 `max_tokens` 的请求（常见是 `/v1/messages/count_tokens`）也不会进保活名单。

0.9.0 起保活走 `host.model.execute`，并钉死这一路自己的凭证（`auth_id`），保证打到存着缓存的那个号上。没有 HTTP 兜底；宿主拒绝时原样显示报错。`messages_url` 仍可解析但不再使用。

多账号：CPA 里每个 Claude 凭证各一张卡，各自的 5h/7d 额度、停线、拦截方式和自动保活开关。「默认设置」作用于没有单独设置的账号。

保活必须是一发真正的 Messages **补全**，用 **cache read** 刷新 TTL，不是 `count_tokens`。`max_tokens=1` 是最便宜的补全；官方还有 `max_tokens: 0` 只做 prefill，但和 thinking 开着不兼容，所以插件继续用 1。

### 做什么

- 所有账号合计最多记住 `max_sessions` 路（默认 30，上限 100），按 CPA 实际选中的账号分组。有 `X-Claude-Code-Session-Id` 时按这个 ID 认对话，`/compact` 后仍是同一路。没有这个头时用「模型 + 第一条用户消息 + system + 账号」，同一句探测发到两个号是两行，不会显示成迁移；compact 可能显示成新的一行，不会猜着并进别的对话
- 从响应流里读出 Claude Code 自己起的会话标题（`claude-haiku` 命名请求的回复）当行名；手动改名仍然优先
- 全新安装时每个账号的自动保活默认关，从 0.8.x 迁移来的设置保持开。新对话默认不保活，状态页勾上才会续；从最后一次对话请求起算，每 50 分钟把上次请求 POST 回本机 `/v1/messages` 一次（`max_tokens=1`，`stream=false`）。thinking / effort 原样带着，避免把缓存键改掉
- 状态页可勾选、取消、改名、忘记某一路，也可点「立刻保活」马上重放这一路；还可改 5 小时额度的停线；顶栏显示 5 小时和 7 天已用
- Claude Code 的 Task / Agent 子代理不进保活名单（带 `X-Claude-Code-Agent-Id`，system 里有 `cc_is_subagent=true`）
- 每个账号可选拦截方式：`block`（默认）此号上已有的对话留在原号、拦到刷新，新会话由 CPA 改走其他号；`migrate` 连已绑定的会话也挪到其他号（缓存会丢）；`off` 不干预。改走其他号需要 CPA 带 `host.routing.set_session_policy`，没有时只剩本地拦截
- 5 小时用量**真到**停线（默认 95%）后才拦对话，不用 cache miss 去估下一发。`/compact` 仍放行。状态页可关掉这道本地拦截。对话和保活都停、又还没读到刷新时间时，会放行一发探测，避免卡死

取消勾选后仍会跟着新消息更新快照。不管勾没勾选，最后一次请求后保留 `session_retention_hours`（默认 72 小时）再清掉；`idle_evict_minutes`（默认 0，关）可以让未勾选的更早清。超过上限时先顶掉未勾选的单句探测，再是其他未勾选的，最后才动最久没说话的。不带会话 ID 的单句请求（Keep Rolling、开号测试等）放在「探测」筛选里，不计入「全部」。

会话名单（连同请求快照，gzip 压缩，去掉 `Authorization`、`X-Api-Key`、`Cookie` 和逐跳头）每 30 秒和关闭时写到 `claude-cache-keepalive.sessions/`（目录 0700、文件 0600），启动时读回。里面有对话正文，所以故意不在 `claude-cache-keepalive.*.json` 备份范围内。重启期间缓存大概率已过期的已勾选会话（距上次锚点超过 TTL 减 2 分钟）恢复成「冷」：不自动保活，等下一轮真实对话或手动点保活再接上。压缩后自动关闭、暂停这些状态都会保留。重启 CPA 会清空 5 小时用量窗口；账号额度会从 CPA 保存的额度快照重新读入。状态页的默认设置和各账号设置写在 `claude-cache-keepalive.settings.json`（v2），重启后仍在；0.8.x 的 v1 文件会迁移一次并另存为 `.v1.bak`。

需要插件 schema 5 及以上的 CPA；按账号改道还需要 `host.routing.set_session_policy`。

### 编译

需要 Go **1.26.10+**（CLIProxyAPI v8 SDK，v8.0.80）和 CGO（Linux 装 `gcc`，macOS 有 Xcode CLI tools）。必须用 **`-buildmode=c-shared`**，不要用 `-buildmode=plugin`。

```bash
make test
make build
```

产物在 `dist/<goos>/<goarch>/claude-cache-keepalive.so`（macOS 是 `.dylib`）。

机器上没有 Go 1.26 时可以用 Docker：

```bash
docker run --rm -e CGO_ENABLED=1 -v "$PWD":/src -w /src golang:1.26 \
  bash -c 'go test ./... && go build -buildvcs=false -buildmode=c-shared -o dist/linux/amd64/claude-cache-keepalive.so .'
```

### 装到 CPA

文件名必须是 `claude-cache-keepalive`：

```text
~/.cli-proxy-api/plugins/linux/amd64/claude-cache-keepalive.so
~/.cli-proxy-api/plugins/darwin/arm64/claude-cache-keepalive.dylib
```

`config.yaml`：

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    claude-cache-keepalive:
      enabled: true
      interval_minutes: 50
      max_tokens: 1
      max_sessions: 30
      session_retention_hours: 72
      idle_evict_minutes: 0
      window_minutes: 300
      stop_percent: 95
      five_hour_budget: 0
      guard_chat: true
```

`plugins.enabled` 必须是 `true`。改完重启 CPA，或走管理 API 热加载。管理接口响应头有 `X-CPA-SUPPORT-PLUGIN: 1` 说明二进制带插件。

管理页有时会把 `claude-cache-keepalive.enabled` 拨回 `false`，重启前看一眼。

### 接到 Claude Code

`~/.claude/settings.json`：

```json
{
  "promptCacheTtl": "1h",
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:8317",
    "ANTHROPIC_AUTH_TOKEN": "<CPA 入口 key>",
    "CLAUDE_CODE_ATTRIBUTION_HEADER": "0"
  }
}
```

网关地址用 `127.0.0.1`。Cursor Gateway 对非 loopback 的 `http://` 会报 `must use https (or http on loopback)`。CPA 默认端口 `8317`。

正常聊一轮后，状态页才会出现会话；空闲约 50 分钟后打第一次保活，或点「立刻保活」。

状态页：

```text
/v0/resource/plugins/claude-cache-keepalive/status
```

0.12.0 起这个地址只是一个不含会话数据的空壳。页面通过 `GET /v0/management/plugins/claude-cache-keepalive/view` 读数据，操作走 `POST /v0/management/plugins/claude-cache-keepalive/actions`，两者都要 CPA 管理密钥。页面会自动读取 CPA 面板在同一站点记住的管理密钥；读不到时只问一次，之后保存在这个浏览器里。

### 5 小时额度

插件不额外打上游查额度，只读已经回来的响应头 `Anthropic-Ratelimit-Unified-5h-Utilization` / `Status` / `Reset`。顶栏 **7 天已用** 读对应的 `7d` 头。

- CPA 对话默认只在用量**已经到 95%** 时本地 429，并拦到用量掉回停线或 `Reset` 到期。cache miss 不拿来估下一发
- 状态页可改「对话停在 x%」（60–99），也可关掉拦截；都写到 `claude-cache-keepalive.settings.json`
- `Reset` 到期后会清掉本地用量。顶栏可能显示 `—`，等下一发 Anthropic 响应带新头；额度表仍保留最近几条记录
- 保活继续用停线后面那一截（1 token + cache read）
- 用到 100% / `rejected` 时保活也停。两边都停且没有 `Reset` 时，放行一发对话探测新额度头
- `/compact`（Claude Code 摘要提示、压缩续写、`context_management` 的 compact edit、或 `Anthropic-Beta` 里带 `compact-2026`）不受停线限制。只是聊「/compact 怎么用」仍按普通对话拦

状态页下方的 **额度记录** 最多 5 条，用来确认有没有真正读到用量头和 cache read/write。你看到的 429 几乎都是 CPA 本地的；正在飞行的那一次拦不住。

`five_hour_budget` 只在没有用量头时当后备。

缓存不命中多半是 **前缀变了**，不是少输出了 1 个 token：`currentDate`、工具描述、skills/MCP 提醒、effort/thinking、5 分钟和 1 小时断点混用，都会整段重写。保活单次大写仍继续心跳，好续上刚付过费的 1h 前缀；连续两次大写才暂停该路。

### 配置

| 字段 | 默认 | 含义 |
|------|------|------|
| `interval_minutes` | 50 | 心跳间隔 |
| `max_tokens` | 1 | 保活输出上限 |
| `max_sessions` | 30 | 最多记住多少路对话（上限 100） |
| `session_retention_hours` | 72 | 最后一次请求后保留多久，重启不丢；`0` 表示只按上限淘汰 |
| `idle_evict_minutes` | 0 | 未勾选的空闲多久就提前清；`0` 表示不按空闲淘汰 |
| `window_minutes` | 300 | 用量窗口，对应 Claude 约 5 小时滚动限额 |
| `stop_percent` | 95 | 5 小时用量到达该百分比时停 CPA 对话。状态页可改 |
| `reserve_percent` | 5 | 停线后面留下的百分比。设了 `stop_percent` 时会被覆盖 |
| `five_hour_budget` | 0 | 没有上游 5h 用量头时的加权后备；`0` 表示只信用量头 |
| `guard_chat` | true | 到达停线后拦截 CPA 上的新 Claude 对话 |
| `guard_chat` → 状态页 | | 状态页按账号选拦截方式（`block` / `migrate` / `off`）；`guard_chat: false` 对应 `off` |
| `diag_log` | true | 每个请求 / 标题回复写一行 `claude-cache-keepalive diag:` 日志（状态页「诊断」）。状态页开关优先 |
| `messages_url` | | 0.9.0 起弃用，忽略 |

### 怎么确认有效

保活响应当里，或状态页额度表「缓存」列：

- `cache_read_input_tokens` 很大，`cache_creation_input_tokens` 接近 0 → 命中，TTL 已刷新
- `cache_creation` 突然变大 → 前缀变了，不要继续空 ping

上游 TTL 若仍是 5 分钟，50 分钟一次来不及。Claude Code 里设 `promptCacheTtl: "1h"`，并让 CPA 原样转发 `anthropic-beta`。
