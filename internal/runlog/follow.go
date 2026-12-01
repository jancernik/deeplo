package runlog

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/jancernik/deeplo/internal/state"
)

var followInterval = 250 * time.Millisecond

// Copies the log of run id to w as it grows until finished reports true, then
// copies the rest. It checks every followInterval and on wake, and waits for a
// missing log unless the run has finished. finished is checked before each
// read, so a final record saved after the last log line ends a complete copy.
func Follow(ctx context.Context, dir, id string, w io.Writer, wake <-chan struct{}, finished func() (bool, error)) error {
	if !state.ValidRunID.MatchString(id) {
		return ErrInvalidRunID
	}
	var file *os.File
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()

	ticker := time.NewTicker(followInterval)
	defer ticker.Stop()
	for {
		done, err := finished()
		if err != nil {
			return err
		}
		if file == nil {
			file, err = OpenFile(dir, id)
			if err != nil && (done || !errors.Is(err, fs.ErrNotExist)) {
				return err
			}
		}
		if file != nil {
			if _, err := io.Copy(w, file); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-wake:
		}
	}
}
