# ExtractGithubStars

A small two-stage pipeline that migrates your GitHub stars into a Notion database.

1. **Stage 1 — `extractgithubstars`** (repo root): fetches every repository you have
   starred, writes them to `stars.md`, and then **unstars all of them**.
2. **Stage 2 — [`notion-import`](notion-import/README.md)**: reads `stars.md` and
   creates one Notion page per repository, grouped by category.

`stars.md` is the contract between the two stages.

> ## ⚠️ Stage 1 is destructive
>
> Running `go run .` in the repo root **removes every star from your GitHub account**.
> There is no confirmation prompt and no flag to skip it. The list is saved to
> `stars.md` first, but back that file up before running (and never re-run Stage 1
> over a hand-categorized `stars.md`; see [Categories](#categories-and-the-starsmd-format)).

## Requirements

- Go 1.22+ for Stage 1, Go 1.26+ for Stage 2
- A GitHub token (Stage 1)
- A Notion internal integration token (Stage 2)

The two stages are **independent Go modules** with no workspace file. `cd` into the
right directory before running any `go` command.

## Configuration

Copy the example env file and fill it in:

```bash
cp .env.example .env
```

| Variable | Used by | Description |
|----------|---------|-------------|
| `GITHUB_TOKEN` | Stage 1 | Classic token with the `user` scope, or a fine-grained token with **Starring** read and write access. |
| `NOTION_TOKEN` | Stage 2 | Internal integration token. The database's parent page must be shared with the integration. |
| `NOTION_DATABASE_ID` | Stage 2 | Optional. Overrides the default database ID; an explicit `-db` flag wins over it. |

`.env` is gitignored. Real environment variables take precedence over `.env` in Stage 2.

## Usage

### Stage 1: export and unstar

```bash
go run .                          # needs GITHUB_TOKEN
# or
go build -o extractgithubstars . && ./extractgithubstars
```

This writes `stars.md` in the current directory, then unstars every repository.

### Categories and the `stars.md` format

Stage 1 writes a **flat** list under a single `# GitHub Stars` heading:

```markdown
- [owner/repo](https://github.com/owner/repo) — description
```

Stage 2 uses `## ` headings as the Notion `Category` select value (`, ` becomes
` · ` because Notion select options cannot contain commas). The committed
`stars.md` was manually reorganized into `## Category` sections after generation.
**Re-running Stage 1 overwrites `stars.md` with the flat format and drops all
categories**, so keep a copy if you want to preserve them.

### Stage 2: import into Notion

```bash
cd notion-import
go run . -dry -md ../stars.md     # parse and print per-category counts; no token needed
go run . -md ../stars.md          # real import; needs NOTION_TOKEN
```

The import is resumable: created page URLs are logged to
`notion-import/.notion_done.log`, and re-runs skip them. See
[`notion-import/README.md`](notion-import/README.md) for Notion integration setup,
all flags, and rate-limiting details.

## Rate limiting

Both stages are deliberately throttled:

- **GitHub:** unstar requests run at 2/s via `golang.org/x/time/rate`. A DELETE costs
  5 points against GitHub's 900 points/min secondary limit, so this leaves headroom.
  `429`/`403` responses honour `Retry-After`.
- **Notion:** a shared token-bucket limiter caps requests at `-rate` per second
  (default 3, Notion's documented average). Workers only hide request latency; the
  limiter sets the real rate.

## Project layout

```
.
├── main.go            # Stage 1: fetch stars, write stars.md, unstar everything
├── stars.md           # Intermediate file shared by both stages
├── .env.example       # Template for local secrets
└── notion-import/     # Stage 2: separate Go module (stdlib only)
    ├── main.go
    └── README.md
```

## Development notes

- There are no automated tests in this repository.
- Stage 2 uses only the Go standard library; Stage 1 depends on `godotenv` and
  `golang.org/x/time/rate`.
- Project conventions for contributors and AI assistants live in [`CLAUDE.md`](CLAUDE.md).
