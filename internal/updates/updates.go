// Package updates finds out whether a newer deeplo release exists.
package updates

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The GitHub repo that publishes the releases.
const Repo = "jancernik/deeplo"

// Redirects to the newest release tag, outside the GitHub API rate limit.
var latestReleaseURL = "https://github.com/" + Repo + "/releases/latest"

var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.+-]*$`)

// Returns the page of a release, given its version without the v.
func ReleaseURL(version string) string {
	return "https://github.com/" + Repo + "/releases/tag/v" + version
}

// Returns the tag of the newest release, such as v1.2.3.
func LatestTag(ctx context.Context) (string, error) {
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, latestReleaseURL, nil)
	if err != nil {
		return "", fmt.Errorf("fetch latest version: %w", err)
	}
	resp, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("fetch latest version: %w", err)
	}
	resp.Body.Close() //nolint:errcheck
	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("fetch latest version: GitHub returned HTTP %d", resp.StatusCode)
	}
	return parseReleaseTag(location)
}

func parseReleaseTag(location string) (string, error) {
	_, tag, _ := strings.Cut(location, "/releases/tag/")
	if !releaseTag.MatchString(tag) {
		return "", fmt.Errorf("fetch latest version: no release found at %s", location)
	}
	return tag, nil
}

// Splits a version like 1.2.3 into its numbers. Fails for development builds and
// prereleases.
func parseVersion(version string) ([]int, bool) {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return nil, false
	}
	numbers := make([]int, len(parts))
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		numbers[i] = number
	}
	return numbers, true
}

const (
	checkInterval = 24 * time.Hour
	retryInterval = time.Hour
)

// Looks for newer releases in the background.
type Checker struct {
	current   string
	enabled   bool
	latestTag func(context.Context) (string, error)
	available atomic.Value
	logger    *slog.Logger
}

// Creates a checker for the running version. Call Start to begin. A disabled checker
// never contacts GitHub.
func NewChecker(current string, enabled bool, logger *slog.Logger) *Checker {
	return &Checker{current: current, enabled: enabled, latestTag: LatestTag, logger: logger}
}

// Returns the newest version when it is newer than the running one, or "".
func (checker *Checker) Available() string {
	version, _ := checker.available.Load().(string)
	return version
}

// Checks now and then once a day until ctx ends. Does nothing when the running version
// is not a plain one like 1.2.3.
func (checker *Checker) Start(ctx context.Context) {
	if !checker.enabled {
		return
	}
	if _, ok := parseVersion(checker.current); !ok {
		checker.logger.Debug("not a plain release version, skipping update checks", "version", checker.current)
		return
	}
	go func() {
		for {
			wait := checkInterval
			if err := checker.check(ctx); err != nil {
				checker.logger.Debug("update check failed", "err", err)
				wait = retryInterval
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (checker *Checker) check(ctx context.Context) error {
	tag, err := checker.latestTag(ctx)
	if err != nil {
		return err
	}
	version := strings.TrimPrefix(tag, "v")
	latest, ok := parseVersion(version)
	current, _ := parseVersion(checker.current)
	if !ok || slices.Compare(latest, current) <= 0 {
		checker.available.Store("")
		return nil
	}
	if version != checker.Available() {
		checker.logger.Info("a new deeplo version is available", "version", version, "current", checker.current)
	}
	checker.available.Store(version)
	return nil
}
