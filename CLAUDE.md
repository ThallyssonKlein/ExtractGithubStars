# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

A two-stage personal pipeline that migrates GitHub stars into a Notion database:

1. **Root program** (`main.go`) — fetches all of the authenticated user's starred repos via the GitHub API, writes them to `stars.md`, then **unstars every one of them**.
2. **`notion-import/`** — a separate program that reads `stars.md` and creates one Notion page per repo.

`stars.md` is the intermediate contract between the two stages and is committed to the repo.

## Two separate Go modules

These are independent modules, each built/run from its own directory:

- Root: `module github.com/thallyssonklein/extractgithubstars` (go 1.22) — deps: `godotenv`, `golang.org/x/time/rate`.
- `notion-import/`: `module notion-import` (go 1.26) — **stdlib only**, no external deps.

There is no workspace file; `cd` into the right directory before running `go` commands.

## Commands

```bash
# Stage 1 — fetch stars, write stars.md, and unstar everything (root dir)
go run .            # needs GITHUB_TOKEN (from .env or env)
go build -o extractgithubstars .

# Stage 2 — import stars.md into Notion (notion-import dir)
cd notion-import
go run . -dry -md ../stars.md      # parse & print per-category counts, no API/token needed
go run . -md ../stars.md           # real import; needs NOTION_TOKEN
```

There are **no tests** in this repo.

## Secrets / configuration

- `GITHUB_TOKEN` — required by the root program. Reading and deleting stars uses the `user` scope on a classic token (or "Starring" read+write on a fine-grained one). Loaded from `.env` via godotenv.
- `NOTION_TOKEN` — required by `notion-import` (an *internal integration* token; the DB's parent page must be shared with that integration or the API returns 401/403). Loaded via a hand-rolled `.env` parser that also checks `../.env`; **real env vars take precedence over `.env`**.
- `NOTION_DATABASE_ID` — optional; an explicit `-db` flag wins over it. Default DB ID is hardcoded in `notion-import/main.go`.
- `.env` is gitignored. See `notion-import/README.md` for full Notion integration setup and flag reference.

## Key behaviors to be aware of

- **Stage 1 is destructive**: `main()` calls `unstarAll` unconditionally after saving `stars.md`. Running `go run .` in the root deletes all of the user's GitHub stars. There is no confirmation prompt or flag to skip it.
- **The two stages disagree on `stars.md` format.** The root program's `saveToMarkdown` writes a *flat* list under a single `# GitHub Stars` heading with no categories. But `notion-import` parses `## ` headers as the `Category` select value (turning `, ` into ` · ` since Notion select options can't contain commas). The committed `stars.md` has been **manually reorganized into `## Category` sections** after generation — regenerating it via Stage 1 will flatten it and drop all categories.
- **Rate limiting is deliberate and central to both programs.** GitHub unstar uses `golang.org/x/time/rate` at 2/s (DELETE costs 5 points against a 900pts/min secondary limit). Notion uses a custom token-bucket `limiter` shared across workers, capped at `-rate` (default 3) req/s; the workers only exist to hide per-request latency — the limiter, not the worker count, sets the true rate.
- **`notion-import` is resumable**: every created page URL is appended to `notion-import/.notion_done.log` (gitignored). Re-running skips URLs already logged, so interrupted/failed runs are safe to restart. It does **not** dedupe against rows already in Notion — only against its own log. Delete the log to force a full re-import. Auth errors (`fatal:` prefix) cancel the whole run immediately.
