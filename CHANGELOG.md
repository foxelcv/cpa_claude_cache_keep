# Changelog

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
