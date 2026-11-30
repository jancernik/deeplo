package daemon

import (
	"strings"
	"testing"
)

func TestSingleInstanceLock(t *testing.T) {
	dataPath := t.TempDir()
	first, err := acquireSingleInstanceLock(dataPath)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := acquireSingleInstanceLock(dataPath); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second lock err = %v, want already running", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := acquireSingleInstanceLock(dataPath)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	_ = again.Close()
}
