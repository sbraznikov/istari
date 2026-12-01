package api

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DaemonLogName is the daemon's log file inside its data directory. A
// rotated log file has the name DaemonLogName + "." + the rotation time in
// UTC, in the layout of daemonLogStamp (spec section 12).
const DaemonLogName = "daemon.log"

// daemonLogStamp is the layout of the rotation time in a rotated log file's
// name.
const daemonLogStamp = "20060102T150405Z"

// DefaultDaemonLogMaxSize is the size at which the daemon rotates its log.
const DefaultDaemonLogMaxSize = 10 << 20

// DaemonLogOptions configures OpenDaemonLog.
type DaemonLogOptions struct {
	// MaxSize is the largest size of daemon.log in bytes; 0 means
	// DefaultDaemonLogMaxSize.
	MaxSize int64
	// Clock gives the rotation time; nil means time.Now.
	Clock func() time.Time
}

// DaemonLog is the daemon's log file. It rotates by size: a write that
// would take daemon.log past MaxSize first renames it to a rotated log file
// and starts a new daemon.log. It is safe for concurrent use.
type DaemonLog struct {
	dir     string
	maxSize int64
	clock   func() time.Time

	mu   sync.Mutex // serializes the writes, the rotation and Close of f
	f    *os.File
	size int64
}

// OpenDaemonLog opens daemon.log in dir for appending; it creates the file
// when there is none.
func OpenDaemonLog(dir string, opts DaemonLogOptions) (*DaemonLog, error) {
	if opts.MaxSize <= 0 {
		opts.MaxSize = DefaultDaemonLogMaxSize
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	l := &DaemonLog{dir: dir, maxSize: opts.MaxSize, clock: opts.Clock}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *DaemonLog) path() string { return filepath.Join(l.dir, DaemonLogName) }

func (l *DaemonLog) open() error {
	f, err := os.OpenFile(l.path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("daemon log: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close() //nolint:errcheck // the stat's error is the one returned
		return fmt.Errorf("daemon log: %w", err)
	}
	l.f, l.size = f, info.Size()
	return nil
}

// Write appends p to daemon.log. When p would take a log that is not empty
// past MaxSize, Write rotates the log first, so one write never spans two
// files. A failed rotation does not lose p: Write still writes it.
func (l *DaemonLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var rotateErr error
	if l.size > 0 && l.size+int64(len(p)) > l.maxSize {
		rotateErr = l.rotate()
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, errors.Join(rotateErr, err)
}

// rotate renames daemon.log to a rotated log file and opens a new
// daemon.log. When a rotated file of the same second is there, it does not
// rotate: a rename would replace that file. When it fails, the writes go on
// to the old file.
func (l *DaemonLog) rotate() error {
	rotated := l.path() + "." + l.clock().UTC().Format(daemonLogStamp)
	if _, err := os.Lstat(rotated); err == nil {
		return nil
	}
	if err := os.Rename(l.path(), rotated); err != nil {
		return fmt.Errorf("daemon log: %w", err)
	}
	old := l.f
	if err := l.open(); err != nil {
		return err
	}
	if err := old.Close(); err != nil {
		return fmt.Errorf("daemon log: %w", err)
	}
	return nil
}

// removeRotatedBefore removes the rotated log files whose rotation time is
// before cutoff and returns how many it removed. The rotation time comes
// from the file's name, not from its mtime. It does not remove daemon.log,
// or a file whose name has no valid rotation time.
func (l *DaemonLog) removeRotatedBefore(cutoff time.Time) (int, error) {
	rotated, err := filepath.Glob(filepath.Join(l.dir, DaemonLogName+".*"))
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, path := range rotated {
		stamp := strings.TrimPrefix(filepath.Base(path), DaemonLogName+".")
		at, err := time.Parse(daemonLogStamp, stamp)
		if err != nil || !at.Before(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil {
			errs = append(errs, fmt.Errorf("daemon log: %w", err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// Close closes daemon.log.
func (l *DaemonLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
