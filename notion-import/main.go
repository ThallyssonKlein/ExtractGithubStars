// Command notion-import reads stars.md and populates a Notion database, one page
// per starred repository. It runs several workers behind a shared token-bucket
// limiter so throughput stays at (but never exceeds) Notion's documented average
// of ~3 requests/second/integration, while still keeping the pipe full despite
// per-request latency. HTTP 429s honour Retry-After; 5xx use exponential backoff.
//
// Usage:
//
//	export NOTION_TOKEN=secret_xxx        # internal integration token
//	go run . -db 174b3f2be69447c18f30680102ae9437 -md ../stars.md
//
// The database's parent page must be shared with the integration
// (Notion: ••• → Connections → your integration), or the API returns 403/404.
//
// The run is resumable: every created page's URL is appended to a checkpoint
// file (default .notion_done.log). Re-running skips URLs already recorded there,
// so an interrupted or rate-limited run can simply be restarted.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	notionAPI     = "https://api.notion.com/v1/pages"
	notionVersion = "2022-06-28"
	maxTextLen    = 2000 // Notion rich_text / title content cap per text object.
)

type repo struct {
	Name        string
	URL         string
	Description string
	Category    string
}

// repoLine matches "- [owner/repo](https://github.com/...) — description".
// Requiring an http(s) URL naturally excludes the table-of-contents anchor
// links ("- [Category](#anchor) (n)").
var repoLine = regexp.MustCompile(`^- \[([^\]]+)\]\((https?://[^)]+)\)\s+—\s+(.*)$`)

func parseMarkdown(path string) ([]repo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var repos []repo
	category := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "## ") {
			// Header -> current category. Notion select options cannot contain
			// commas, so mirror the DB naming and turn ", " into " · ".
			category = strings.ReplaceAll(strings.TrimSpace(line[3:]), ", ", " · ")
			continue
		}
		m := repoLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		desc := strings.TrimSpace(m[3])
		if desc == "_No description_" {
			desc = ""
		}
		repos = append(repos, repo{
			Name:        m[1],
			URL:         m[2],
			Description: truncate(desc, maxTextLen),
			Category:    category,
		})
	}
	return repos, sc.Err()
}

// loadDotEnv reads a simple KEY=VALUE .env file and sets any keys that are not
// already present in the process environment (so real env vars win). It supports
// blank lines, "#" comments, an optional "export " prefix, and single/double
// quoted values. Missing files are ignored. The first existing path is used.
func loadDotEnv(paths ...string) (string, error) {
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", err
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			key, val, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.TrimSpace(key)
			val = strings.TrimSpace(val)
			if len(val) >= 2 {
				if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
					val = val[1 : len(val)-1]
				}
			}
			if key != "" {
				if _, present := os.LookupEnv(key); !present {
					os.Setenv(key, val)
				}
			}
		}
		return path, nil
	}
	return "", nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Trim on a rune boundary.
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// limiter is a token bucket refilled at ratePerSec tokens/second with a small
// burst. wait() blocks until a token is available; aggregate request rate across
// all workers therefore never exceeds ratePerSec.
type limiter struct {
	tokens chan struct{}
}

func newLimiter(ctx context.Context, ratePerSec, burst int) *limiter {
	l := &limiter{tokens: make(chan struct{}, burst)}
	for i := 0; i < burst; i++ {
		l.tokens <- struct{}{}
	}
	go func() {
		t := time.NewTicker(time.Second / time.Duration(ratePerSec))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				select {
				case l.tokens <- struct{}{}:
				default: // bucket full
				}
			}
		}
	}()
	return l
}

func (l *limiter) wait(ctx context.Context) error {
	select {
	case <-l.tokens:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type pageProps struct {
	Parent     map[string]string `json:"parent"`
	Properties map[string]any    `json:"properties"`
}

func buildBody(dbID string, r repo) ([]byte, error) {
	props := map[string]any{
		"Name": map[string]any{
			"title": []any{map[string]any{"text": map[string]any{"content": truncate(r.Name, maxTextLen)}}},
		},
		"URL": map[string]any{"url": r.URL},
	}
	if r.Description != "" {
		props["Description"] = map[string]any{
			"rich_text": []any{map[string]any{"text": map[string]any{"content": r.Description}}},
		}
	}
	if r.Category != "" {
		props["Category"] = map[string]any{"select": map[string]any{"name": r.Category}}
	}
	return json.Marshal(pageProps{
		Parent:     map[string]string{"database_id": dbID},
		Properties: props,
	})
}

// createPage performs one POST with retry handling. Returns nil on success.
func createPage(ctx context.Context, client *http.Client, token, dbID string, r repo, lim *limiter) error {
	body, err := buildBody(dbID, r)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	const maxAttempts = 6
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := lim.wait(ctx); err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, notionAPI, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Notion-Version", notionVersion)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			backoff(ctx, attempt)
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return nil
		case resp.StatusCode == 429:
			wait := parseRetryAfter(resp.Header.Get("Retry-After"), attempt)
			lastErr = fmt.Errorf("429 rate_limited")
			if !sleep(ctx, wait) {
				return ctx.Err()
			}
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			// Auth / sharing problem: no point retrying, and it will affect every
			// row, so surface it as fatal.
			return fmt.Errorf("fatal: HTTP %d — check NOTION_TOKEN and that the database is shared with the integration. Body: %s", resp.StatusCode, respBody)
		case resp.StatusCode == 409 || resp.StatusCode == 500 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 || resp.StatusCode == 529:
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, respBody)
			backoff(ctx, attempt)
		default:
			// 400 and friends: validation error specific to this row. Don't retry.
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, respBody)
		}
	}
	return fmt.Errorf("gave up after %d attempts: %w", maxAttempts, lastErr)
}

func parseRetryAfter(h string, attempt int) time.Duration {
	if h != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(h)); err == nil {
			return time.Duration(secs) * time.Second
		}
	}
	return backoffDur(attempt)
}

func backoffDur(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt-1)) * 500 * time.Millisecond
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func backoff(ctx context.Context, attempt int) { sleep(ctx, backoffDur(attempt)) }

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// checkpoint records the URLs of successfully created pages so the run can resume.
type checkpoint struct {
	mu   sync.Mutex
	f    *os.File
	done map[string]bool
}

func openCheckpoint(path string) (*checkpoint, error) {
	done := map[string]bool{}
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				done[line] = true
			}
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &checkpoint{f: f, done: done}, nil
}

func (c *checkpoint) has(url string) bool { return c.done[url] }

func (c *checkpoint) mark(url string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintln(c.f, url)
}

func (c *checkpoint) close() { c.f.Close() }

func main() {
	var (
		dbID       = flag.String("db", "174b3f2be69447c18f30680102ae9437", "Notion database ID")
		mdPath     = flag.String("md", "../stars.md", "path to stars.md")
		ckptPath   = flag.String("checkpoint", ".notion_done.log", "resume checkpoint file")
		workers    = flag.Int("workers", 5, "concurrent workers")
		ratePerSec = flag.Int("rate", 3, "max requests/second (Notion avg limit is 3)")
		dry        = flag.Bool("dry", false, "parse and report counts per category, then exit (no token/API needed)")
		envPath    = flag.String("env", ".env", "path to a .env file (also tries ../.env); real env vars take precedence")
	)
	flag.Parse()

	if loaded, err := loadDotEnv(*envPath, "../.env"); err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", *envPath, err)
		os.Exit(1)
	} else if loaded != "" {
		fmt.Printf("Loaded env from %s\n", loaded)
	}
	// Allow the database ID to come from the environment / .env too, but let an
	// explicit -db flag win over it.
	dbFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "db" {
			dbFlagSet = true
		}
	})
	if v := os.Getenv("NOTION_DATABASE_ID"); v != "" && !dbFlagSet {
		*dbID = v
	}

	repos, err := parseMarkdown(*mdPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", *mdPath, err)
		os.Exit(1)
	}
	fmt.Printf("Parsed %d repositories from %s\n", len(repos), *mdPath)

	if *dry {
		counts := map[string]int{}
		var order []string
		for _, r := range repos {
			if counts[r.Category] == 0 {
				order = append(order, r.Category)
			}
			counts[r.Category]++
		}
		for _, c := range order {
			fmt.Printf("  %4d  %s\n", counts[c], c)
		}
		return
	}

	token := os.Getenv("NOTION_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "error: NOTION_TOKEN environment variable is required")
		os.Exit(1)
	}

	ckpt, err := openCheckpoint(*ckptPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error opening checkpoint: %v\n", err)
		os.Exit(1)
	}
	defer ckpt.close()

	// Filter out already-created rows.
	var todo []repo
	for _, r := range repos {
		if !ckpt.has(r.URL) {
			todo = append(todo, r)
		}
	}
	skipped := len(repos) - len(todo)
	if skipped > 0 {
		fmt.Printf("Skipping %d already in checkpoint; %d to create\n", skipped, len(todo))
	}
	if len(todo) == 0 {
		fmt.Println("Nothing to do. Done.")
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	lim := newLimiter(ctx, *ratePerSec, *ratePerSec)
	client := &http.Client{Timeout: 30 * time.Second}

	start := time.Now()
	est := time.Duration(float64(len(todo))/float64(*ratePerSec)) * time.Second
	fmt.Printf("Creating pages with %d workers at %d req/s (est. ~%s)...\n", *workers, *ratePerSec, est.Round(time.Second))

	jobs := make(chan repo)
	var created, failed int64

	var wg sync.WaitGroup
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				if err := createPage(ctx, client, token, *dbID, r, lim); err != nil {
					if ctx.Err() != nil {
						return
					}
					atomic.AddInt64(&failed, 1)
					fmt.Fprintf(os.Stderr, "FAILED %s: %v\n", r.URL, err)
					if strings.HasPrefix(err.Error(), "fatal:") {
						stop() // cancel everything on auth/sharing errors
						return
					}
					continue
				}
				ckpt.mark(r.URL)
				n := atomic.AddInt64(&created, 1)
				if n%50 == 0 || int(n)+int(atomic.LoadInt64(&failed)) == len(todo) {
					fmt.Printf("  %d/%d created (%.1f/s)\n", n, len(todo), float64(n)/time.Since(start).Seconds())
				}
			}
		}()
	}

	for _, r := range todo {
		if ctx.Err() != nil {
			break
		}
		jobs <- r
	}
	close(jobs)
	wg.Wait()

	fmt.Printf("\nDone in %s: %d created, %d failed.\n", time.Since(start).Round(time.Second), created, failed)
	if failed > 0 {
		fmt.Println("Re-run the same command to retry failed rows (checkpoint skips successes).")
		os.Exit(1)
	}
}
