package api_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
)

func TestADaemonLogWriteThatGoesPastMaxSizeRotatesTheLogFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	t0 := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	l, err := api.OpenDaemonLog(dir, api.DaemonLogOptions{MaxSize: 64, Clock: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	// Each line is less than 64 bytes; the two lines together are more.
	first := "2026/11/24 09:00:00 the first line of the log\n"
	second := "2026/11/24 09:00:00 the second line of the log\n"
	for _, line := range []string{first, second} {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{"daemon.log", "daemon.log.20261124T090000Z"}
	if !slices.Equal(names, want) {
		t.Fatalf("files = %v, want %v", names, want)
	}
	for name, content := range map[string]string{"daemon.log": second, "daemon.log.20261124T090000Z": first} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != content {
			t.Errorf("%s = %q, want %q", name, got, content)
		}
	}
}
