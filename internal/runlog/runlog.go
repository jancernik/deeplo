// Package runlog handles per-deployment run log files.
package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/state"
)

var ErrInvalidRunID = errors.New("invalid run ID format")

// Opens the log for run id in dir. A missing log wraps fs.ErrNotExist.
func OpenFile(dir, id string) (*os.File, error) {
	if !state.ValidRunID.MatchString(id) {
		return nil, ErrInvalidRunID
	}
	return os.Open(filepath.Join(dir, id+".log"))
}

type RunLog struct {
	file  *os.File
	mutex sync.Mutex
}

// Opens dir/id.log for appending, creating dir and the file when missing.
func Open(dir, id string) (*RunLog, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create run log dir: %w", err)
	}
	path := filepath.Join(dir, id+".log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("open run log: %w", err)
	}
	return &RunLog{file: file}, nil
}

func (runLog *RunLog) Println(line string) {
	if runLog == nil {
		return
	}
	runLog.mutex.Lock()
	defer runLog.mutex.Unlock()
	fmt.Fprintln(runLog.file, line) //nolint:errcheck
}

func (runLog *RunLog) Logf(format string, args ...any) {
	if runLog == nil {
		return
	}
	runLog.mutex.Lock()
	defer runLog.mutex.Unlock()
	ts := time.Now().UTC().Format("15:04:05Z")
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(runLog.file, "[%s] %s\n", ts, msg) //nolint:errcheck
}

// Appends p. Errors are ignored so a failing log never fails the command it records.
func (runLog *RunLog) Write(p []byte) (int, error) {
	if runLog == nil {
		return len(p), nil
	}
	runLog.mutex.Lock()
	defer runLog.mutex.Unlock()
	_, _ = runLog.file.Write(p)
	return len(p), nil
}

func (runLog *RunLog) Close() error {
	if runLog == nil {
		return nil
	}
	return runLog.file.Close()
}
