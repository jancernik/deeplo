package engine

import (
	"os"
	"path/filepath"
	"testing"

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
