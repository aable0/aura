# AGENTS.md

Aura is a self-hosted queue UI: YT Music URL → `yt-dlp` download → `beet import` (interactive, under a PTY) → the music library. One Go binary (`module aura`, Go 1.22+) serves it; the frontend is plain HTML, CSS and JavaScript, embedded in the binary. It usually runs on a small Linux server (for example an ARM board) and is deployed over SSH.

`README.md` is for visitors. This file is for whoever changes the code.

## Hard rules

- **Never run `go build` or `go mod tidy` on the deploy host.** On a small board it locks the machine up. Cross-compile on a dev machine with `scripts/cross-build.sh`.
- **No cgo.** `CGO_ENABLED=0`, one static binary. The job store is a JSON file on purpose (no SQLite).
- **No frontend build step.** No bundler, no npm; third-party code is vendored under `web/static/vendor/`.
- **No real hosts, paths or secrets in tracked files.** They belong in the gitignored `deploy/aura.env` (server) and `deploy/deploy.env` (dev machine).
- There is no CI and no linter config. Code is gofmt-clean; don't reformat files you didn't change. Run the unit tests and check against the code and scripts.

## Repository structure

```text
.
├── AGENTS.md
├── README.md                 # for visitors: what it is, start here, run it yourself
├── LICENSE                   # MIT
├── main.go                   # wiring; embeds web/**
├── assets/screenshot.png     # README screenshot (made-up albums, no real data)
├── deploy/
│   ├── aura.env.example      # server settings → deploy/aura.env on the server
│   ├── aura.service          # systemd unit template (/opt/aura, user "aura")
│   └── deploy.env.example    # deploy target → deploy/deploy.env on the dev machine
├── scripts/
│   ├── cross-build.sh        # build for the server
│   ├── deploy.sh             # build, copy, restart
│   └── install-systemd.sh    # on the server: install the unit for this folder and user
├── internal/
│   ├── auth/                 # HMAC-signed cookie sessions, login rate limit
│   ├── config/               # env loading and defaults
│   ├── db/                   # JSON job store (one file)
│   ├── health/               # yt-dlp / deno / cookies / disk checks and updates
│   ├── notify/               # job notifications: ntfy and Web Push
│   ├── ptyhub/               # PTY process wrapper
│   ├── push/                 # Web Push subscriptions, VAPID keys, delivery
│   ├── queue/                # worker, log fan-out, prompt detection (queue.go) and parsing (prompt.go)
│   ├── server/               # HTTP routes, SSE, WebSocket
│   └── ytmusic/              # YT Music album search, testdata/search_albums.json
└── web/
    ├── templates/            # index.html, login.html
    └── static/               # app.css, app.js, sw.js, manifest.json, icons/, fonts/, vendor/xterm/
```

`main.go` wires `config.Load()` → `db.Open($AURA_DATA/jobs.json)` → `queue.Worker` + `LogHub` → `health.Checker` → `server.New` (a `net/http` `ServeMux`).

## Commands

- Build: `go build ./...` · Vet: `go vet ./...`
- Test: `go test ./...`. Covers prompt detection and parsing, terminal sanitising, the job store, auth, the PTY wrapper, the health tool runner, Web Push delivery and the search parser. Needs `sh`, but not yt-dlp or beets.
- Run locally: `AURA_PASSWORD=dev AURA_WEB_DIR=web go run .` (state in `./data`, downloads in `./inbox`).
- Cross-compile: `./scripts/cross-build.sh [output]`. Sets `CGO_ENABLED=0`, `GOOS=linux`, `GOARCH=arm64` (override through the environment, e.g. `GOARCH=amd64`), writes `./aura-$GOOS-$GOARCH`, and also runs `go mod tidy`.
- Deploy: `./scripts/deploy.sh`. Cross-builds, rsyncs the binary and `web/` to the server, restarts the service and prints its status, over one multiplexed SSH session (one password prompt). The target is `AURA_DEPLOY_HOST` / `AURA_DEPLOY_DIR` (optionally `AURA_DEPLOY_ARCH`), from the environment or `deploy/deploy.env`; there is no default host. It changes a real machine: run it only when asked.

## How a job runs

- One job at a time. The worker polls `NextQueued` every 500 ms and takes the highest-`Priority` queued job, FIFO on ties.
- Download goes into `$AURA_INBOX/incoming-<timestamp>-job<id>/`. The title is the first subdirectory (`detectTitle`) unless the job came from search and already has one.
- `beet import` then runs under a PTY with `TERM=xterm-256color`. The job is `importing`, or `needs_input` while beets waits for an answer.
- **Done means empty.** A job is `done` only if beets leaves no audio files in the session directory; `cleanupSession` then deletes it. Leftovers (an aborted prompt where beets still exits 0, for example) are reported as `failed: import incomplete…`, so the UI offers retry and a notification goes out. This assumes beets' `import.move`; in copy mode every import would look incomplete.
- **What happens to the session directory:**
  - Cancelled download, or a failed one with no audio: removed.
  - Failed download that left tracks (yt-dlp continues past a bad playlist item, then exits non-zero), or a failed import: kept, since the audio may be recoverable.
  - Retry (only for `failed` / `cancelled` jobs) deletes it first through `Worker.DiscardSession`, which only touches direct `incoming-*` children of the inbox.
- Download progress is parsed from yt-dlp's `[download] NN%` lines and spread across playlist items with `[download] Downloading item N of M` (yt-dlp runs with `--newline`; those lines are not written to the job log). Progress lives in memory only.

## Beets prompts

- **Detection** (`internal/queue/queue.go`): after stripping ANSI, beet output is matched against `beetPromptTokens`, including the `➜` marker that beets' `input_options` puts on every menu.
- **Parsing** (`internal/queue/prompt.go`): `parseBeetPrompt` turns the open question into options (the capitalised letter of each menu entry, `[X]` is the default), numbered candidates, or a free-text field.
- **API:** `GET /api/jobs` returns it as `prompt` (memory only), with a `seq` that changes for every new question. `POST /api/jobs/{id}/answer` `{seq, answer}` types the answer plus Enter, or returns 409 if that question is no longer open, so a double tap cannot answer the next one.
- A prompt that does not parse leaves `prompt` null, and the UI points at the terminal.
- **Stall watchdog:** if a beets upgrade rewords its prompts, detection falls back to this. After `importIdleTimeout` (5 min) without output the job is flagged `needs_input` and notified anyway. When that happens, update the phrases and the parser together with `queue_test.go` and `prompt_test.go`.

## Notifications

- Events: `needs_input` when beets asks something, and `done` / `failed` / `cancelled` when a job ends. Both channels go through `notify.Notifier`.
- `needs_input` is deferred, not dropped, while someone typed into the terminal within the last minute.
- **ntfy:** `AURA_NOTIFY_URL` (any ntfy-compatible topic; blank is off), optional `AURA_NOTIFY_TOKEN` as a Bearer token.
- **Web Push:**
  - Needs HTTPS (plain HTTP has no service workers), and on iOS 16.4+ the home-screen app.
  - The VAPID key pair and the subscriptions live in `$AURA_DATA/push.json` (0600). Losing it invalidates every subscription; the UI notices the key mismatch and asks to turn push on again.
  - A broken `push.json` only disables push; the queue still starts.
  - 404 / 410 from the push service removes that subscription.
  - The VAPID subject defaults to the origin the device subscribed from; `AURA_PUSH_SUBJECT` overrides it (`mailto:` or `https:`).
  - Users turn it on and test it under Settings.

## Auth and HTTP

- `AURA_PASSWORD` is required; startup is fatal without it. Failed logins are limited globally to 10 per minute (429).
- `AURA_SESSION_SECRET` is optional. Unset, a random secret is generated per process and sessions die on restart; set, it must be at least 16 bytes.
- The session cookie gets `Secure` only when the request arrived over HTTPS (`r.TLS` or `X-Forwarded-Proto: https`), so a LAN or VPN install over plain HTTP still works.
- Routes use Go 1.22 method and wildcard patterns (`GET /api/jobs/{id}`). All `/api/` and `/ws/` routes need the session cookie: API calls get a JSON 401, page loads redirect to `/login`.
- Open without a session: `/login`, `/static/` and `GET /sw.js`.
- The WebSocket origin is checked, same-origin by default. `AURA_ALLOWED_ORIGINS` adds host patterns (comma-separated).

## Tools and health

- `AURA_PATH` is prepended to `PATH` at startup, and the child tools (`yt-dlp`, `beet`, `deno`, `pipx`) inherit it. Don't set `PATH=` in `cmd.Env`: a later duplicate replaces the prepended value.
- yt-dlp gets `--cookies $AURA_COOKIES` explicitly when that file exists, for downloads and for the cookie test, so both always use the same file.
- `/api/health` is cached for 60 s; `?refresh=1` forces a re-check. The version check calls the GitHub releases API.
- Health actions shell out: `pipx upgrade yt-dlp`, `deno upgrade`, and `yt-dlp -F` in `TestCookies`.
- Disk health reports `inbox` and `data` (where `jobs.json` lives). The UI hides `data` when it shares a filesystem with `inbox`. `AURA_DISK_WARN_GB` is the low-space threshold for either path.

## Album search

- `GET /api/search?q=` (cached 5 min per query) calls YouTube Music's undocumented `youtubei/v1/search` endpoint as the `WEB_REMIX` client, without cookies, filtered to albums (singles and EPs included).
- Results are queued as `albums` in `POST /api/jobs`, which keeps title, artist, year and an https thumbnail on the job. Pasted links have none of that.
- They are queued as `https://music.youtube.com/browse/MPREb_…` URLs, which yt-dlp redirects to the album's `OLAK5uy_` playlist.
- If search returns nothing or errors, check `clientVersion` and the renderer field names in `internal/ytmusic` first, then refresh `testdata/search_albums.json`. Downloads are unaffected.

## Persistence

Weak by design. Don't build features that assume durable logs.

- Job logs live in memory and are flushed to `jobs.json` only on status updates.
- On startup `ResetInterrupted` marks in-flight jobs (`downloading` / `importing` / `needs_input`) as `failed: interrupted by restart`.
- Only the newest 200 jobs keep their logs (`keepLogJobs` in `internal/db`); older finished jobs keep metadata only.
- `AURA_DATA` and `AURA_INBOX` default to `./data` and `./inbox` under the working directory, made absolute at startup.

## Web UI

- `web/**` is compiled in through `//go:embed` in `main.go`, so editing it needs a rebuild. The exception: with `AURA_WEB_DIR` set to a directory containing `static/` and `templates/`, `main.go` serves from disk. An unusable directory is logged and the embedded copy is used.
- **Type:** the platform UI font, named explicitly (`-apple-system`, Segoe UI, Roboto, Noto Sans), not `system-ui`: a desktop with a monospace GTK font would turn the whole app mono. IBM Plex Mono only for the log and the terminal.
- Cover thumbnails are Google image URLs, resized client-side through their `=wN-hN` suffix.
- **Home-screen app:** `web/static/manifest.json`, icons in `web/static/icons/` (opaque PNGs rendered from `icon.svg` with `rsvg-convert`), and Apple meta tags in both templates. PWA assets must live under `/static/`, because every other path is behind auth and would redirect to `/login`.
- **Service worker:** served without auth at `GET /sw.js` (from `static/sw.js`) so its scope is `/`. It only shows push notifications and deliberately has no fetch handler and no cache.

## Deploy files

- `deploy/aura.env` and `deploy/deploy.env` are gitignored; copy the `.example` files.
- `deploy/aura.service` is a template for `/opt/aura` and user `aura`. `scripts/install-systemd.sh` fills in the real folder and user. The unit caps memory at 512M.
- The server keeps its own `deploy/aura.env`; `scripts/deploy.sh` never touches it, nor the installed unit.
