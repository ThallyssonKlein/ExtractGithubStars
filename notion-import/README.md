# notion-import

Reads `stars.md` and creates one Notion page per repository in the **GitHub Stars**
database, grouped by the `Category` select property.

- **Database:** https://app.notion.com/p/174b3f2be69447c18f30680102ae9437
- **Database ID:** `174b3f2be69447c18f30680102ae9437`
- Properties: `Name` (title), `URL`, `Description`, `Category` (select, 22 options)

## One-time setup

The Go script talks to the Notion REST API directly, which needs an **internal
integration token** (the Claude/Notion connection used to create the DB can't be
reused by a standalone process).

1. Create an internal integration → https://www.notion.so/my-integrations
   → **New integration** → copy the token (`ntn_...` / `secret_...`).
2. Share the database with it: open the **Stars** page in Notion →
   **•••** → **Connections** → add your integration. (Sharing the parent page is
   enough; the database inherits access.)

## Run

Provide the token via a `.env` file (recommended) or a real environment variable.

**`.env`** (looked up as `.env` in the current dir, then `../.env`; real env vars
take precedence over it):

```dotenv
NOTION_TOKEN=ntn_your_token_here
# optional — overrides the built-in default database ID:
# NOTION_DATABASE_ID=174b3f2be69447c18f30680102ae9437
```

```bash
cd notion-import
go run . -md ../stars.md          # reads ../.env automatically
# or point at a specific file:
go run . -md ../stars.md -env /path/to/.env
```

**Or** export it directly:

```bash
export NOTION_TOKEN=ntn_your_token_here
go run . -md ../stars.md
```

Preview parsing first without hitting the API:

```bash
go run . -dry -md ../stars.md
```

## Rate limiting

Notion allows an **average of ~3 requests/second per integration** (bursts
allowed) plus a secondary **~1000 requests / 5 min** cap. The script runs a shared
token-bucket limiter at `-rate` req/s (default **3** = 900/5min, safely under both
limits) feeding `-workers` (default 5) workers — the workers only exist to hide
per-request latency; the limiter is what caps the actual rate.

- HTTP **429** → honours the `Retry-After` header.
- HTTP **5xx / 529** and network errors → exponential backoff (max 30s, 6 attempts).
- HTTP **401/403** → aborts immediately with a hint (token missing or DB not shared).

~1416 rows at 3/s ≈ **8 minutes**.

## Resumable

Every created page's URL is appended to `.notion_done.log`. Re-running skips URLs
already there, so an interrupted or partially-failed run is safe to restart — it
only creates what's missing. Delete that file to force a full re-import (note: it
does **not** deduplicate against rows already in Notion, only against its own log).

## Flags

| Flag | Default | Meaning |
|------|---------|---------|
| `-db` | `174b3f2be69447c18f30680102ae9437` | Notion database ID |
| `-md` | `../stars.md` | Path to the markdown file |
| `-checkpoint` | `.notion_done.log` | Resume log |
| `-workers` | `5` | Concurrent workers |
| `-rate` | `3` | Max requests/second |
| `-env` | `.env` | Path to a `.env` file (also tries `../.env`) |
| `-dry` | `false` | Parse & report counts, no API calls |

Environment / `.env` keys: `NOTION_TOKEN` (required), `NOTION_DATABASE_ID` (optional).
