# PocketForge

**A GitHub clone small enough to host on your phone.**
Real `git clone / push / pull` over HTTPS, forks, issues, pull requests (with merge), releases, organizations, webhooks and search — in a single Go binary that runs in Termux on a Realme 6 (8 GB RAM) without melting the battery or the flash storage.

- **Author:** Vaibhav (legal name)
- **GitHub profile:** https://github.com/thisisforlearn
- **Hugging Face:** https://huggingface.co/neko-i-am-a-cat
- **GitLab profile:** https://gitlab.com/neko-meow
- **License:** GNU General Public License v3 — https://www.gnu.org/licenses/gpl-3.0.en.html · `Copyright © 2026 Vaibhav, PocketForge`

> Project status: v0.1.0 local build. Remote repositories are created after the first smoke test (see *Official places* below — links activate on first push).

---

## Official places where the code is available

1. **GitHub** — https://github.com/thisisforlearn/pocketforge *(repo to be created on first publish; profile: https://github.com/thisisforlearn)*
2. **GitLab** — https://gitlab.com/neko-meow/pocketforge *(note: the most updated one will be GitHub)*
3. **Email request** at the following emails (sorted by priority):
   - a. **nekomeowpurr@proton.me**
   - b. **nekosite@proton.me** (backup)

## Contributing / commits

The code can be committed by using the official project link that is in this readme:

through:

1. GitHub.com
2. By e-mail — priority: **a. nekomeowpurr@proton.me**, **b. nekosite@proton.me (backup)**

And if you want to give some suggestion for the project, then you can email by suggestion to the same addresses.

All commits credit the project author's GitHub profile: https://github.com/thisisforlearn (author/committer name: **Vaibhav**).

---

## Quick start — Termux (Realme 6, the target)

Keep everything in Termux home (`~/pocketforge`). **Never** put the project or its database in `/sdcard` — the FUSE layer there is ~10× slower, wears flash, and strips executable permissions.

```sh
# one copy-paste — works on a fresh phone with nothing downloaded yet:
# clone from GitHub, automatically falling back to the GitLab mirror.
command -v git >/dev/null 2>&1 || pkg install -y git
rm -rf ~/pocketforge
git clone https://github.com/thisisforlearn/pocketforge.git ~/pocketforge \
  || { rm -rf ~/pocketforge; git clone https://gitlab.com/neko-meow/pocketforge.git ~/pocketforge; }
cd ~/pocketforge
sh install.sh
```

That single command:

1. installs the only prerequisites it needs (`git`, Go, `termux-services`) — skips anything already present,
2. builds a stripped binary: `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o pocketforge .`,
3. creates `~/pocketforge/data` (SQLite DB + bare repos),
4. installs a runit service (`$PREFIX/var/service/pocketforge/run`) with `GOMEMLIMIT=200MiB` so it auto-restarts within a second of any crash and GC stays aggressive enough to dodge Android's Low Memory Killer,
5. installs **`git-start`** and **`git-s`** into `$PREFIX/bin` (see below),
6. prints your phone's LAN URL.

Then:

```sh
git-start            # start PocketForge (or: git-s)
# open http://<phone-ip>:8080 and register — the FIRST account becomes admin
```

### `git-start` / `git-s` — flexible for your other self-hosted projects

Both commands come from one generic launcher (`scripts/selfhost-launch.sh`, installed to `$PREFIX/bin/git-start` with `git-s` as its sibling):

- `git-start` — start **pocketforge** (default).
- `git-s` — if it's already running, show status; otherwise start it.
- `git-start <name>` — start any registered service: `git-start list`, `git-start status <name>`, `git-start stop <name>`.
- Register more projects in `~/.config/selfhost/services.conf` — one line each: `name|dir|binary|addr|memlimit`. The installer writes the pocketforge entry for you; add your next phone-hosted project the same way and `git-start <that-name>` just works. It uses runit (`sv`) when a service exists and falls back to a supervised `nohup` run otherwise.

### Reliability on a phone

- **Auto-restart:** runit + `termux-services` (install script sets it up; also `termux-wake-lock` guarded/optional).
- **Graceful shutdown:** `SIGINT`/`SIGTERM` via `signal.NotifyContext` — in-flight requests drain (25 s) and SQLite closes cleanly.
- **Soft memory cap:** `GOMEMLIMIT` (default `200MiB`, tunable in the run script / launcher registry).

## Quick start — desktop dev (Windows/Linux/macOS)

Needs: Go ≥ 1.22 and `git` on PATH (PocketForge shells out to native `git` — see *How git works*).

```powershell
# clone first (GitHub primary, GitLab backup), then build + run:
git clone https://github.com/thisisforlearn/pocketforge.git pocketforge
if (-not (Test-Path pocketforge)) { git clone https://gitlab.com/neko-meow/pocketforge.git pocketforge }
Set-Location pocketforge
go mod tidy
go build -trimpath -ldflags="-s -w" -o pocketforge .
.\pocketforge.exe -addr :8080 -data ./data
```

Flags/env: `-addr` / `POCKETFORGE_ADDR`, `-data` / `POCKETFORGE_DATA_DIR`, `POCKETFORGE_SITE_NAME`, `POCKETFORGE_MAX_PUSH_MB` (hard push cap, default 1024 MiB protecting phone flash).

---

## How it works

### Real git: smart HTTP via native git

`git clone`, `git push` and `git pull` are the real thing — PocketForge maps `GET /{owner}/{repo}.git/info/refs`, `POST .../git-upload-pack` and `POST .../git-receive-pack` onto `git upload-pack` / `git receive-pack --stateless-rpc` running against bare repositories (`data/repos/<id>.git`). Native git is the gold standard here: pure-Go push stacks have long-standing capability-interop bugs with real `git` clients, while `git http-backend`-style servers are boring and correct. Termux already ships git, so there is no extra dependency to fight.

Auth on the git endpoints: HTTP Basic with **username + personal access token** (Settings → tokens) as the password — or the token as a Bearer header. Public repos clone anonymously; private repos and all pushes require permission. Unauthenticated pushes are rejected.

### Pushes over 90 MB are split into ≤40 MB parts

A single `git push` is one pack on the wire — the git protocol cannot split one pack across pushes without breaking every client. So PocketForge splits **server-side**: an incoming push is streamed to disk (never fully in RAM) in parts of at most **40 MiB per part**; if the push exceeds **90 MiB** it is stored/handled as *n* such parts (progress bar in the server log per part), then the parts are concatenated back into one stream for `git receive-pack`. Small pushes use a single part. Guarantees:

- **No RAM spike** on the phone (1 MiB copy buffer, disk spool) — the Android LMK stays bored.
- **No silent data loss** and no broken `git push` UX: you `git push` once, exactly as usual.
- A hard cap (`POCKETFORGE_MAX_PUSH_MB`, default 1024 MiB) stops a runaway push from filling phone flash.

(The chunker is `internal/chunkstore`, fully unit-tested with part-size assertions.)

### Database: pure-Go SQLite, tuned for UFS flash

- Driver: `modernc.org/sqlite` — **pure Go, zero CGO**. Builds fast on Termux, no C-compiler errors for git operations, no `mattn/go-sqlite3`.
- `PRAGMA journal_mode=WAL` (concurrent reads/writes, no “database is locked” storms),
  `synchronous=NORMAL` (half the fsyncs, safe in WAL, kinder to flash),
  `temp_store=MEMORY`, 2 MB page cache, `busy_timeout=5000`, foreign keys on.
- `db.SetMaxOpenConns(1)` — writes are serialized by SQLite anyway; one connection means no lock collisions from Go goroutines.

### UI: server-rendered, mobile-first, no slop

- Go `html/template` SSR + one hand-written CSS file (system fonts, Console-style graphite palette with amber for people/actions and cool blue for git objects, no gradients, no JS framework, no webfonts). Everything (CSS included) is embedded in the binary — one file to copy to the phone.
- 44 px touch targets, sticky top bar, bottom safe-area padding, works in a phone browser over LAN/Tailscale.
- Light, hand-rolled safe Markdown (all HTML escaped first; link allowlist) for READMEs/issues/PRs.

### Permissions model (exactly as specified)

- **First registered account = instance admin (you).**
- Open registration by default (admin can close it or create accounts manually in `/admin`).
- **Creating original repositories requires admin authorization** (`can_create_repo`) — admin toggles it per-user in `/admin`.
- **Forking any project you can read is always allowed**, approval or not (a fork may be *more* private than its source, never looser).
- Collaborators per repo: read / write (push) / admin. Per-repo **public/private**.
- Organizations: org admins create repos under the org; the org profile page manages members.

Features: code browsing (tree/file/commits/diff), branches (incl. delete, default-branch switching), issues + comments, pull requests open/list/preview-diff/**merge** (conflict-safe, temp-clone merge), fork→PR flow across repos, stars, releases (git tag + downloadable `.tar.gz`/`.zip` source archives of any branch/tag), repo & code search, JSON API (`/api/health`, `/api/repos`, `/api/search`), webhooks (`push`, `pull_request`, `issues`, `release`, `fork`; HMAC-SHA256 signature header), personal access tokens, org management, settings/admin panels, graceful shutdown.

## Quality gates (run before every commit)

```sh
go vet ./...
go test ./...            # includes a real end-to-end test: register → push → clone →
                         # fork → feature push → PR → merge → issue → release →
                         # private-repo invisibility, using real git over HTTP
gofmt -l .
```

## Project layout

```
main.go                     entrypoint: flags/env, memory limit, graceful HTTP server
internal/store/             SQLite schema + all persistence/permissions
internal/gitops/            native-git operations on bare repos (log/tree/diff/merge/archive…)
internal/web/               SSR handlers: pages, auth/CSRF, git smart-HTTP, API, webhooks
internal/web/templates/     embedded page templates (+ layout)
internal/web/static/        embedded CSS (the whole UI weight budget)
internal/chunkstore/        >90MB push spooler (≤40MB parts, streaming, progress)
internal/markdown/          safe Markdown subset renderer
scripts/install-termux.sh   one-copy-paste Termux installer
scripts/selfhost-launch.sh  generic git-start/git-s launcher (any self-hosted service)
scripts/pocketforge.run     runit run script (GOMEMLIMIT, wake-lock, exec)
install.sh                  root entry point → scripts/install-termux.sh
```

Notes & honesty: browser end-to-end testing is part of the test suite above plus manual smoke runs; the integration test drives the *real* pages and real git. The Termux installer itself is tested for shell correctness but, like any phone-targeted installer, `sh install.sh` on the actual device is the final proof. Termux Go builds are first-class (pure-Go SQLite, `CGO_ENABLED=0`).

## License

GNU GENERAL PUBLIC LICENSE Version 3, 29 June 2007 — see [LICENSE](LICENSE) and https://www.gnu.org/licenses/gpl-3.0.en.html

Copyright © 2026 Vaibhav (PocketForge) · Author: Vaibhav · https://github.com/thisisforlearn
