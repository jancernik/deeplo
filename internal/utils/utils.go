// Package utils contains small shared helpers
package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func ShortSha(sha string) string {
	if len(sha) >= 8 {
		return sha[:8]
	}
	return sha
}

// Replaces path with data through a temp file and rename, so readers see
// either the old or the new content.
func AtomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp file: %w", err)
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return nil
}

// Formats when relative to now, such as "5m ago", or as a date after a week.
// A zero time is "-".
func RelativeTime(when, now time.Time) string {
	if when.IsZero() {
		return "-"
	}
	elapsed := now.Sub(when)
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed.Minutes()))
	case elapsed < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed.Hours()))
	case elapsed < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(elapsed.Hours()/24))
	default:
		return when.UTC().Format("2006-01-02")
	}
}

// Keeps the last Limit bytes written to it.
type TailBuffer struct {
	Limit int
	data  []byte
}

func (buffer *TailBuffer) Write(p []byte) (int, error) {
	buffer.data = append(buffer.data, p...)
	if extra := len(buffer.data) - buffer.Limit; extra > 0 {
		buffer.data = buffer.data[extra:]
	}
	return len(p), nil
}

func (buffer *TailBuffer) String() string { return string(buffer.data) }
