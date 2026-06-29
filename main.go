package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"golang.org/x/time/rate"
)

const (
	baseURL           = "https://api.github.com"
	perPage           = 100
	maxConcurrentGets = 5
	// DELETE costs 5 points; secondary limit is 900 points/min → max 180/min.
	// Using 2/sec (120/min) leaves comfortable headroom.
	unstarPerSec = 2
)

type StarredRepo struct {
	FullName    string `json:"full_name"`
	HTMLURL     string `json:"html_url"`
	Description string `json:"description"`
}

func newClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

func apiRequest(client *http.Client, method, url, token string) (*http.Response, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return client.Do(req)
}

var lastPageRe = regexp.MustCompile(`<[^>]+[?&]page=(\d+)>; rel="last"`)

func parseLastPage(linkHeader string) int {
	matches := lastPageRe.FindStringSubmatch(linkHeader)
	if len(matches) < 2 {
		return 1
	}
	n, err := strconv.Atoi(matches[1])
	if err != nil {
		return 1
	}
	return n
}

func fetchPage(client *http.Client, token string, page int) ([]StarredRepo, string, error) {
	url := fmt.Sprintf("%s/user/starred?per_page=%d&page=%d", baseURL, perPage, page)
	resp, err := apiRequest(client, "GET", url, token)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("unexpected status %d on page %d", resp.StatusCode, page)
	}

	var repos []StarredRepo
	if err := json.NewDecoder(resp.Body).Decode(&repos); err != nil {
		return nil, "", fmt.Errorf("decoding page %d: %w", page, err)
	}

	return repos, resp.Header.Get("Link"), nil
}

func fetchAllStars(client *http.Client, token string) ([]StarredRepo, error) {
	fmt.Print("  Fetching page 1...")
	firstPage, linkHeader, err := fetchPage(client, token, 1)
	if err != nil {
		return nil, fmt.Errorf("page 1: %w", err)
	}
	fmt.Printf(" got %d repos\n", len(firstPage))

	lastPage := parseLastPage(linkHeader)
	if lastPage == 1 {
		return firstPage, nil
	}

	fmt.Printf("  Fetching pages 2..%d in parallel (up to %d concurrent)...\n", lastPage, maxConcurrentGets)

	type result struct {
		index int
		repos []StarredRepo
		err   error
	}

	results := make([]result, lastPage-1)
	sem := make(chan struct{}, maxConcurrentGets)
	var wg sync.WaitGroup

	for i := 2; i <= lastPage; i++ {
		wg.Add(1)
		go func(page int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			repos, _, err := fetchPage(client, token, page)
			results[page-2] = result{index: page, repos: repos, err: err}
			if err == nil {
				fmt.Printf("  Page %d: %d repos\n", page, len(repos))
			}
		}(i)
	}

	wg.Wait()

	allRepos := make([]StarredRepo, 0, lastPage*perPage)
	allRepos = append(allRepos, firstPage...)
	for _, r := range results {
		if r.err != nil {
			return nil, fmt.Errorf("page %d: %w", r.index, r.err)
		}
		allRepos = append(allRepos, r.repos...)
	}

	return allRepos, nil
}

func saveToMarkdown(repos []StarredRepo, filename string) error {
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer f.Close()

	fmt.Fprintf(f, "# GitHub Stars\n\n")
	fmt.Fprintf(f, "Total: %d repositories\n\n", len(repos))

	for _, r := range repos {
		desc := r.Description
		if desc == "" {
			desc = "_No description_"
		}
		fmt.Fprintf(f, "- [%s](%s) — %s\n", r.FullName, r.HTMLURL, desc)
	}

	return nil
}

func unstar(client *http.Client, token string, repo StarredRepo) error {
	parts := strings.SplitN(repo.FullName, "/", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid repo name: %s", repo.FullName)
	}
	url := fmt.Sprintf("%s/user/starred/%s/%s", baseURL, parts[0], parts[1])

	resp, err := apiRequest(client, "DELETE", url, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		retryAfter := resp.Header.Get("Retry-After")
		if secs, err := strconv.Atoi(retryAfter); err == nil && secs > 0 {
			fmt.Printf("  Rate limited — waiting %ds...\n", secs)
			time.Sleep(time.Duration(secs) * time.Second)
		} else {
			time.Sleep(60 * time.Second)
		}
		// Retry once after backoff
		return unstar(client, token, repo)
	}

	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status %d for %s", resp.StatusCode, repo.FullName)
	}

	return nil
}

func unstarAll(client *http.Client, token string, repos []StarredRepo) error {
	limiter := rate.NewLimiter(unstarPerSec, 1)

	jobs := make(chan StarredRepo, len(repos))
	errs := make(chan error, len(repos))

	const workers = 4
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for repo := range jobs {
				if err := limiter.Wait(context.Background()); err != nil {
					errs <- err
					continue
				}
				if err := unstar(client, token, repo); err != nil {
					errs <- fmt.Errorf("%s: %w", repo.FullName, err)
				} else {
					fmt.Printf("  Unstarred: %s\n", repo.FullName)
				}
			}
		}()
	}

	for _, repo := range repos {
		jobs <- repo
	}
	close(jobs)
	wg.Wait()
	close(errs)

	var errMsgs []string
	for err := range errs {
		errMsgs = append(errMsgs, err.Error())
	}
	if len(errMsgs) > 0 {
		return fmt.Errorf("errors during unstar:\n%s", strings.Join(errMsgs, "\n"))
	}

	return nil
}

func main() {
	_ = godotenv.Load()

	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "error: GITHUB_TOKEN environment variable is required")
		os.Exit(1)
	}

	client := newClient()

	fmt.Println("==> Fetching starred repositories...")
	stars, err := fetchAllStars(client, token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("==> Found %d starred repositories\n\n", len(stars))

	fmt.Println("==> Saving to stars.md...")
	if err := saveToMarkdown(stars, "stars.md"); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("==> Saved.\n")

	fmt.Println("==> Unstarring all repositories...")
	if err := unstarAll(client, token, stars); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("\n==> Done! All repositories unstarred.")
}
