package updates

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestParseReleaseTag verifies the tag is read from the releases/latest redirect,
// and that other redirect targets are rejected.
func TestParseReleaseTag(t *testing.T) {
	cases := []struct {
		name     string
		location string
		want     string
		wantErr  bool
	}{
		{
			name:     "release tag",
			location: "https://github.com/jancernik/deeplo/releases/tag/v0.2.1",
			want:     "v0.2.1",
		},
		{
			name:     "prerelease tag",
			location: "https://github.com/jancernik/deeplo/releases/tag/v1.0.0-rc.1",
			want:     "v1.0.0-rc.1",
		},
		{
			name:     "no published release",
			location: "https://github.com/jancernik/deeplo/releases",
			wantErr:  true,
		},
		{
			name:     "extra path segment",
			location: "https://github.com/jancernik/deeplo/releases/tag/v0.2.1/extra",
			wantErr:  true,
		},
		{
			name:     "login redirect",
			location: "https://github.com/login",
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReleaseTag(tc.location)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got tag %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("tag = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLatestTag verifies the lookup reads the redirect without following it,
// and reports the status when there is no redirect.
func TestLatestTag(t *testing.T) {
	origURL := latestReleaseURL
	t.Cleanup(func() { latestReleaseURL = origURL })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			http.Redirect(w, r, "/releases/tag/v1.2.3", http.StatusFound)
		case "/releases/tag/v1.2.3":
			t.Error("the redirect should not be followed")
		default:
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(server.Close)

	latestReleaseURL = server.URL + "/latest"
	got, err := LatestTag(context.Background())
	if err != nil {
		t.Fatalf("LatestTag: %v", err)
	}
	if got != "v1.2.3" {
		t.Errorf("version = %q, want %q", got, "v1.2.3")
	}

	latestReleaseURL = server.URL + "/limited"
	if _, err := LatestTag(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Errorf("expected an HTTP 429 error, got: %v", err)
	}
}

func newTestChecker(current string, latestTag func(context.Context) (string, error)) (*Checker, *bytes.Buffer) {
	var log bytes.Buffer
	checker := NewChecker(current, true, slog.New(slog.NewTextHandler(&log, nil)))
	checker.latestTag = latestTag
	return checker, &log
}

func TestChecker_FindsOnlyNewerReleases(t *testing.T) {
	cases := []struct{ current, tag, want string }{
		{"0.2.2", "v0.2.3", "0.2.3"},
		{"0.9.0", "v0.10.0", "0.10.0"},
		{"0.2.2", "v1.0.0", "1.0.0"},
		{"0.2.2", "v0.2.2", ""},
		{"0.3.0", "v0.2.9", ""},
		{"0.2.2", "v0.3.0-rc.1", ""},
	}
	for _, testCase := range cases {
		checker, _ := newTestChecker(testCase.current, func(context.Context) (string, error) { return testCase.tag, nil })
		if err := checker.check(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := checker.Available(); got != testCase.want {
			t.Errorf("%s with %s released: got %q, want %q", testCase.current, testCase.tag, got, testCase.want)
		}
	}
}

func TestChecker_ForgetsAWithdrawnRelease(t *testing.T) {
	tag := "v0.3.0"
	checker, _ := newTestChecker("0.2.2", func(context.Context) (string, error) { return tag, nil })
	for _, want := range []string{"0.3.0", ""} {
		if err := checker.check(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := checker.Available(); got != want {
			t.Errorf("with %s released: got %q, want %q", tag, got, want)
		}
		tag = "v0.2.2"
	}
}

func TestChecker_ChecksDailyAndRetriesFailuresSooner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		var checks []time.Duration
		checker, log := newTestChecker("0.2.2", func(context.Context) (string, error) {
			checks = append(checks, time.Since(start))
			if len(checks) == 2 {
				return "", errors.New("offline")
			}
			return "v0.3.0", nil
		})
		checker.Start(ctx)
		time.Sleep(26 * time.Hour)
		synctest.Wait()
		if len(checks) != 3 || checks[0] != 0 || checks[1] != 24*time.Hour || checks[2] != 25*time.Hour {
			t.Errorf("checks at %v", checks)
		}
		if checker.Available() != "0.3.0" {
			t.Errorf("available = %q", checker.Available())
		}
		if got := strings.Count(log.String(), "a new deeplo version is available"); got != 1 {
			t.Errorf("logged %d times:\n%s", got, log)
		}
	})
}

func TestChecker_DisabledNeverChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checker := NewChecker("0.2.2", false, slog.New(slog.DiscardHandler))
		checker.latestTag = func(context.Context) (string, error) {
			t.Error("checked")
			return "v0.3.0", nil
		}
		checker.Start(context.Background())
		synctest.Wait()
	})
}

func TestLatestTag_StopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LatestTag(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestChecker_SkipsVersionsThatAreNotPlain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []string{"dev", "local", "0.2.2-4-g1b354da-dirty", "1.0.0-rc.1"} {
			checker, _ := newTestChecker(version, func(context.Context) (string, error) {
				t.Errorf("%s: checked", version)
				return "", nil
			})
			checker.Start(context.Background())
			synctest.Wait()
		}
	})
}
