package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
)

// retentionPaths returns the files and directories on disk of each table of
// [retention] (spec section 12). branches are remote, so they have none.
func retentionPaths(dataDir, home string) map[string][]string {
	logs, _ := filepath.Glob(filepath.Join(home, "Library", "Logs", "istari.log.*"))
	db := filepath.Join(dataDir, api.DatabaseName)
	return map[string][]string{
		"events":      {db, db + "-wal", db + "-shm"},
		"transcripts": {filepath.Join(dataDir, "runs")},
		"daemon_log":  append([]string{filepath.Join(home, "Library", "Logs", "istari.log")}, logs...),
		"workspaces":  {filepath.Join(dataDir, "workspaces")},
		"repos":       {filepath.Join(dataDir, "repos")},
	}
}

// retentionChecks returns one doctor row per table of [retention]: its mode,
// its after and the size of its data on disk. A row never fails doctor.
func retentionChecks(cfg *config.Config, dataDir string) []doctorCheck {
	home, _ := os.UserHomeDir()
	paths := retentionPaths(dataDir, home)
	var checks []doctorCheck
	for _, table := range cfg.Retention.Tables() {
		c := doctorCheck{Name: "retention " + table.Name, OK: true, Detail: table.Rule.Mode}
		if table.Rule.After != "" {
			c.Detail += " after " + table.Rule.After
		}
		files, local := paths[table.Name]
		if !local {
			c.Detail += ", remote"
			checks = append(checks, c)
			continue
		}
		size, err := sizeOf(files)
		if err != nil {
			c.OK, c.Warn = false, true
			c.Detail += ", size not known: " + err.Error()
		} else {
			c.Detail += ", " + formatSize(size)
		}
		checks = append(checks, c)
	}
	return checks
}

// sizeOf returns the sum of the sizes of the files under paths. An absent
// path has size 0.
func sizeOf(paths []string) (int64, error) {
	var total int64
	for _, p := range paths {
		err := filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
	}
	return total, nil
}

// formatSize returns n bytes as a number and a unit.
func formatSize(n int64) string {
	return fmt.Sprintf("%d B", n)
}
