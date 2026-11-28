---
name: followapi-backend
description: Senior engineering guide for the FollowUP Go backend (`followapi`). Use when implementing features, fixing bugs, writing tests, auditing API contracts, or building/operating/deploying the pure-Go (`CGO_ENABLED=0`) server (`cmd/server`), CLI (`cmd/cli`), REST `/api/v1/*` handlers, `/api/v1/ws` WebSocket hub, Web Push worker pool, or MySQL/SQLite persistence layer inside `go/`.
---

# FollowUP Go Backend (`followapi`)

`followapi` is a pure-Go (`CGO_ENABLED=0`), zero-C-dependency backend API, WebSocket hub, and concurrent Web Push service (`go.mod`: Go `1.26.0`, `chi/v5`, `gorilla/websocket`, `webpush-go`, `go-sql-driver/mysql`, `modernc.org/sqlite`). This skill covers the **Go backend only**.

## 1. Essential Commands

Run all commands from the `go/` module root:

```powershell
# Vet & run all integration/unit tests (embedded SQLite, zero external DB required)
$env:CGO_ENABLED="0"; go vet ./...; go test -timeout 30s -count=1 -v ./...

# Build server & operations CLI binaries
$env:CGO_ENABLED="0"
go build -o bin/followapi.exe ./cmd/server
go build -o bin/followapi-cli.exe ./cmd/cli

# Cross-compile Linux amd64 (matches .github/workflows/ci.yml)
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -o bin/followapi-linux-amd64 ./cmd/server
go build -o bin/followapi-cli-linux-amd64 ./cmd/cli

# Operations CLI (loads .env from working directory)
.\bin\followapi-cli.exe deployment-check
.\bin\followapi-cli.exe send-daily-reminders --day=2026-11-26
.\bin\followapi-cli.exe create-ceo
.\bin\followapi-cli.exe set-password --email=user@company.com
.\bin\followapi-cli.exe generate-vapid
```

## 2. Architecture & Package Map

- **Entrypoints**:
  - [cmd/server/main.go](../../../cmd/server/main.go): Loads `.env`, opens DB (`BootstrapSQLite` for SQLite), wires `app.New(cfg, db)`, starts 12-worker Web Push pool, runs optional `08:00` `Asia/Baghdad` daily reminder ticker when `ENABLE_DAILY_SCHEDULER=true`, serves HTTP/WS with graceful shutdown.
  - [cmd/cli/main.go](../../../cmd/cli/main.go): Ops CLI (`create-ceo`, `set-password`, `send-daily-reminders`, `deployment-check`, `generate-vapid`).
- **Router & Middleware** ([internal/app/app.go](../../../internal/app/app.go)):
  - Global: `httpx.Recoverer` -> `httpx.Gzip` -> `httpx.RequestContext(cfg)` -> `httpx.CORS(cfg)`.
  - Protected `/api/v1/*`: `a.Auth.Middleware` -> `httpx.RateLimitAPI(cfg)` -> `a.Advanced.ReadOnlyMiddleware`.
  - Public: `GET /` (API info), `GET /up` (`200 {"ok":true}`), `GET /docs`, `GET /docs/openapi.yaml`, `POST /api/v1/auth/login` (`RateLimitLogin`), `GET /api/v1/ws`, `POST /api/v1/webhooks/github`.
- **Internal Packages**:
  - **Core/Infra**: `config`, `dbx` (dual MySQL/SQLite, `Tx`, `Queryer`, `ParseTime`, `FormatDBTime`, `Placeholders`, `InInt64`, `InsertIgnore`, `ForUpdate`, `NextCode`), `httpx` (CORS, rate limits, Cloudflare/proxy IP extraction, `DecodeMap`/`DecodeJSON` with `UseNumber()`, errors), `store` (user/team/setting models, cached user loaders, `CleanMap`), `access` (RBAC predicates, cached project/member/status/phase loaders), `i18n` (`ar`/`en` message catalog), `support` (`Asia/Baghdad` calendar helpers, leap-day birthdays, Arabic/Latin search normalization, IP matcher, `TruncateRunes`).
  - **Auth & Realtime**: `auth` (Sanctum `<id>|<plain>` SHA-256 tokens, `$2y$`/`$2b$` bcrypt, lockout, 30-day `auth_sessions`, 60s token cache, async throttled `last_seen_at`), `ws` (`/api/v1/ws` hub: `5s` JSON auth frame, `25s` ping, `65s` pong wait, `4401` forced sign-out), `push` (VAPID Web Push 12-worker HTTP/2 pool, batch query, `Urgency: high`, tag coalescing, `404`/`410` auto-prune), `notifications` (preference-aware storage, `dedup_key` via `INSERT IGNORE`, WS + async push).
  - **Governance & Audit**: `advanced` (CEO switches, custom roles, banner, `RequireFeature` -> `403 FEATURE_OFF`, `ReadOnlyMiddleware` -> `423 READ_ONLY`, `diffRules`, `normSet`), `audit` (append-only `audit_logs`), `admin` (user/team CRUD, CSV/JSON import, sessions, health, audit search/detail).
  - **Product Domains**: `projects`, `tasks`, `bugs`, `chat`, `attachments`, `avatars`, `announcements`, `monitoring`, `performance`, `ratings`, `celebrations`, `trials`, `reports`, `search`, `github`, `reminders`.

## 3. Non-Negotiable Engineering Rules

1. **SQLite Transaction Deadlock Prevention (`internal/dbx`)**:
   - Production MySQL uses `MaxOpenConns(25)` with `interpolateParams=true`; local dev/tests SQLite uses `MaxOpenConns(1)`.
   - **NEVER call `s.db.Query*`, `s.db.Exec*`, or `store.Load*` inside `s.db.Tx(ctx, func(tx *sql.Tx) error { ... })`**. Querying `s.db` while `tx` holds the only SQLite connection deadlocks immediately. Load read-only lookups before opening `s.db.Tx(...)` or pass `tx`.
   - Keep schema changes mirrored in both [docs/schema.sql](../../../docs/schema.sql) and [internal/dbx/schema_sqlite.go](../../../internal/dbx/schema_sqlite.go).
2. **`json.Number` Parsing (`internal/httpx`)**:
   - JSON decoding uses `UseNumber()`. Dynamic map integers arrive as `json.Number`. Always accept `json.Number`, `float64`, `int`, and `int64` in numeric parsers (`toIntStrict`, `toFloat64`, `int64Val`).
3. **Omit Nil Pointers in JSON (`store.CleanMap`)**:
   - Wrap optional response maps with `store.CleanMap(m, keepNullKeys...)`, which strips both untyped `nil` and typed `nil` pointers (`*int64`, `*string` via `reflect`). Audit entries must omit `actor_id` and `target.id` when absent rather than emitting `null`.
4. **Error Codes & Localization (`httpx`, `i18n`, `advanced`)**:
   - All `409` conflict errors use `"code": "BAD_STATE"` (never `"CONFLICT"`).
   - Feature-disabled mutations use `s.advanced.RequireFeature` (`403 FEATURE_OFF`, CEO exempt).
   - Read-only mode (`423 READ_ONLY`) exempts CEO and `isOwnBookkeepingRoute` (`auth/logout`, `notifications/read-all`, `notifications/preferences`, `me/avatar`, `me/push-subscriptions`, `notifications/*/read`, `chats/*/read`, `announcements/*/seen`, `monitoring/notes/*/seen`).
   - Always pass full `i18n` keys (e.g., `"api.admin.birth_date_" + msg`, `"api.tasks.assignee_invalid"`).
5. **Cache & Socket Invalidation After Commits**:
   - Users/roles/teams mutated -> `store.InvalidateUsersCache()`
   - Projects/members/statuses/phases mutated -> `access.InvalidateProjectsCache()`
   - User deactivated, password changed, or session revoked -> `s.ws.InvalidateAuthUser(uid)` + `s.ws.CloseUnauthorizedUser(uid)` / `CloseUnauthorizedSessions(sids)` (`4401`)
   - CEO live config / job / active state changed -> `s.ws.NotifySiteLive()` (and `s.InvalidateCache()` in `advanced`).
6. **Security & Secrets**:
   - Never log, expose, or commit `.env`, `DB_PASSWORD`, `APP_KEY`, `VAPID_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET`, or Sanctum tokens.
   - Trust `CF-Connecting-IP` / `X-Forwarded-For` only from configured/Cloudflare proxy CIDRs.

## 4. Critical Endpoint Contracts & Pitfalls

- **`GET /api/v1/search`** (`internal/search`): Returns `{q, hits}` (8 max per kind across `project`, `task`, `bug`, `announcement`, `person` — never separate top-level arrays).
- **Task Assignment** (`internal/tasks`): Any active non-admin user can be assigned (`422` `assignee_id` -> `api.tasks.assignee_invalid` on inactive/admin). Non-members auto-join `project_members`, log `member_added` to `project_events`, call `access.InvalidateProjectsCache()`, and receive `project_added`. Unchanged ex-member assignees on `PATCH` do not fail edits.
- **GitHub** (`internal/github`): `GET /tasks/{id}/github` & `/bugs/{id}/github` return `{enabled, repos, items}` (`{enabled: false, repos: [], items: []}` when disabled or `features.github` is off for non-CEO). `github_pr_merged` notifies the **task assignee only** (never PM) with `data["note"] = "owner/repo #n"`.
- **Daily Reminders** (`internal/reminders`): `task_due_soon` / `task_overdue` -> assignee only; `bug_late` -> developer + PM only (never reporter); deduplicated once per `(kind, entityID, it.due, userID)` using `it.due` (never run day). `birthday_today` / `birthday_soon` -> active `monitor` + `ceo` only (never birthday user or staff) with `due` and **no** `age`/`date`.
- **Admin, Audit & CSV Import** (`internal/admin`):
  - `HandleAudit`: push SQL filters (`kind`, `action` + aliases, `actor_id`, `ip`, Baghdad `from`/`to`) into `WHERE` before `LIMIT`; when `q` or `ip` is set, scan without an artificial row cap until 200 matches. `q` matches target label, actor Arabic/English names & email, client IP, `changes` (`field`/`from`/`to`), action key, and bilingual action phrases.
  - `HandleSessions`: 30-day window (`AddDate(0, 0, -30)`).
  - `team_joined`: include `data["note"] = teamName`; notify new `lead_id` on team create/update.
  - Unknown `custom_role` validates on field `"role"`; `mapImportRole` maps Arabic & English `ROLES` titles.
- **Ratings / Monitoring / Reports / Attachments / Projects / Advanced**:
  - `ratings.ReasonTypes`: `quality`, `deadlines`, `teamwork`, `attitude`, `incident`, `other`.
  - `POST /monitoring/notes/{id}/share`: reads `user_ids` (error key `share_ids`).
  - `GET /reports/overview`: `people` sorts with final `UserID ASC` tie-breaker.
  - `attachments.HandleDownload`: serve `image/*` as `Content-Disposition: attachment`; keep voice/audio `inline`.
  - `projects`: truncate `from`/`to` status & phase history (`<= 250` runes) for MySQL `VARCHAR(255)`.
  - `advanced`: `normSet` normalizes `[]any`/`[]string`/`[]int` to prevent false `X -> X` history rows; `diffRules` records `banner` removal (`map -> nil`).

## 5. Verification & Windows Production Deploy Checklist

1. Add/update coverage in [internal/app/app_test.go](../../../internal/app/app_test.go) or package tests.
2. Run `$env:CGO_ENABLED="0"; go vet ./...; go test -timeout 30s -count=1 ./...` and verify exit code `0`.
3. Production `.env` requires `ENABLE_DAILY_SCHEDULER=true` (or external cron running `send-daily-reminders`) and `performance_criteria` row `id = 1`.
4. Before rebuilding `bin/followapi.exe` on Windows, stop the running `followapi.exe` process cleanly, rebuild `followapi.exe` + `followapi-cli.exe`, run `.\bin\followapi-cli.exe deployment-check`, restart `.\bin\followapi.exe`, and verify `/up` (`200`) and `/api/v1/ws` (`101 Switching Protocols`).
