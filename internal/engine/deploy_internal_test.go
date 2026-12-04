package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/runlog"
)

func TestLogSection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writes []string
		want   string
	}{
		{"no output adds nothing", nil, "before\nafter\n"},
		{"header once before the output", []string{"a\n", "b\n"}, "before\n\n--- out ---\na\nb\nafter\n"},
		{"unterminated last line is closed", []string{"a\nb"}, "before\n\n--- out ---\na\nb\nafter\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runLog, err := runlog.Open(dir, "1700000000-aaaaaaaa")
			if err != nil {
				t.Fatal(err)
			}
			runLog.Println("before")
			section := &logSection{runLog: runLog, header: "--- out ---"}
			for _, write := range tc.writes {
				if _, err := section.Write([]byte(write)); err != nil {
					t.Fatal(err)
				}
			}
			section.end()
			runLog.Println("after")
			if err := runLog.Close(); err != nil {
				t.Fatal(err)
			}

			data, err := os.ReadFile(filepath.Join(dir, "1700000000-aaaaaaaa.log"))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Errorf("log = %q, want %q", data, tc.want)
			}
		})
	}
}

func TestWriteImageReport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report *compose.ImageReport
		want   string
	}{
		{"nothing changed", &compose.ImageReport{}, "\n--- Image changes ---\n  No image changed\n"},
		{"changed and new", &compose.ImageReport{Changed: []compose.ImageChange{
			{Container: "app-cache-1", Image: "redis:7", To: "sha256:0123456789abcdef"},
			{Container: "app-web-1", Image: "nginx:latest", From: "sha256:aaaaaaaaaaaaaaaa", To: "bbbbbbbbbbbbbbbb"},
		}}, "\n--- Image changes ---\n  app-cache-1: redis:7 new -> 0123456789ab\n  app-web-1: nginx:latest aaaaaaaaaaaa -> bbbbbbbbbbbb\n"},
		{"short IDs kept", &compose.ImageReport{Changed: []compose.ImageChange{
			{Container: "c", Image: "i:t", From: "sha256:abc", To: "def"},
		}}, "\n--- Image changes ---\n  c: i:t abc -> def\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runLog, err := runlog.Open(dir, "1700000000-aaaaaaaa")
			if err != nil {
				t.Fatal(err)
			}
			writeImageReport(runLog, tc.report)
			if err := runLog.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "1700000000-aaaaaaaa.log"))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Errorf("log = %q, want %q", data, tc.want)
			}
		})
	}
}
