package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/harness"
)

// A transcript is a run's events, one JSON object per line, in numbered
// parts: <run>.jsonl, then <run>.1.jsonl, <run>.2.jsonl… A part that grows
// past the size limit is closed and the next one begins; parts are never
// rewritten, so a reader's position stays valid (spec section 10: run output
// in rotated files, the log refers to them).
type transcript struct {
	path string // part 0
	max  int64
	part int
	f    *os.File
	size int64
}

// partPath returns the path of part n of the transcript at path.
func partPath(path string, n int) string {
	if n == 0 {
		return path
	}
	return strings.TrimSuffix(path, ".jsonl") + "." + strconv.Itoa(n) + ".jsonl"
}

// transcriptLine is one line of a transcript: a harness event with the time
// at which the runner wrote it. The event's fields stay at the top level, so
// the line still decodes as a harness.Event; a line of the old format has no
// "at".
type transcriptLine struct {
	harness.Event
	At time.Time `json:"at"`
}

// write appends e to the transcript with the time at, in UTC.
func (t *transcript) write(e harness.Event, at time.Time) error {
	line, err := json.Marshal(transcriptLine{Event: e, At: at.UTC()})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if t.f != nil && t.size > 0 && t.size+int64(len(line)) > t.max {
		closeErr := t.f.Close()
		t.f, t.size = nil, 0
		t.part++
		if closeErr != nil {
			return closeErr
		}
	}
	if t.f == nil {
		if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(partPath(t.path, t.part), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		t.f = f
	}
	n, err := t.f.Write(line) // one write per line: a reader never sees half of one
	t.size += int64(n)
	return err
}

func (t *transcript) close() error {
	if t.f == nil {
		return nil
	}
	return t.f.Close()
}

// removeTranscript removes every part of the transcript at path. It removes
// the last part first: a removal that stops half-way leaves parts 0..n, and
// the next removal finds them all.
func removeTranscript(path string) error {
	n := 0
	for {
		if _, err := os.Stat(partPath(path, n)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return err
		}
		n++
	}
	for i := n - 1; i >= 0; i-- {
		if err := os.Remove(partPath(path, i)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// TranscriptPos is a reader's position in a transcript.
type TranscriptPos struct {
	Part   int   `json:"part"`
	Offset int64 `json:"offset"`
}

// ReadTranscript returns the complete lines after pos, across parts, and the
// position after them.
func ReadTranscript(path string, pos TranscriptPos) ([]json.RawMessage, TranscriptPos, error) {
	lines := []json.RawMessage{}
	for {
		f, err := os.Open(partPath(path, pos.Part))
		if errors.Is(err, os.ErrNotExist) {
			return lines, pos, nil
		}
		if err != nil {
			return nil, pos, err
		}
		if _, err := f.Seek(pos.Offset, io.SeekStart); err != nil {
			f.Close() //nolint:errcheck // opened only to read; the seek's error is the one returned
			return nil, pos, err
		}
		r := bufio.NewReader(f)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil { // not a complete line yet
				break
			}
			pos.Offset += int64(len(line))
			lines = append(lines, json.RawMessage(line[:len(line)-1]))
		}
		f.Close() //nolint:errcheck // opened only to read, and what was read is complete lines
		if _, err := os.Stat(partPath(path, pos.Part+1)); err != nil {
			return lines, pos, nil
		}
		pos = TranscriptPos{Part: pos.Part + 1} // this part is closed: go on with the next
	}
}
