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
// Without a home directory, daemon_log has none either.
func retentionPaths(dataDir string) map[string][]string {
	db := filepath.Join(dataDir, api.DatabaseName)
	paths := map[string][]string{
		"events":      {db, db + "-wal", db + "-shm"},
		"transcripts": {filepath.Join(dataDir, "runs")},
		"workspaces":  {filepath.Join(dataDir, "workspaces")},
		"repos":       {filepath.Join(dataDir, "repos")},
	}
	// The launchd log of istari daemon install and its rotated files.
	if home, err := os.UserHomeDir(); err == nil {
		log := daemonLogPath(home)
		rotated, _ := filepath.Glob(log + ".*")
		paths["daemon_log"] = append([]string{log}, rotated...)
	}
	return paths
}

// daemonLogPath returns the file that launchd writes the daemon log to, as
// istari daemon install configures it.
func daemonLogPath(home string) string {
	return filepath.Join(home, "Library", "Logs", "istari.log")
}

// retentionChecks returns one doctor row per table of [retention]: its mode,
// its after and the size of its data on disk. A row never fails doctor.
func retentionChecks(cfg *config.Config, dataDir string) []doctorCheck {
	paths := retentionPaths(dataDir)
	var checks []doctorCheck
	for _, table := range cfg.Retention.Tables() {
		c := doctorCheck{Name: "retention " + table.Name, OK: true, Detail: table.Rule.Mode}
		if table.Rule.After != "" {
			c.Detail += " after " + table.Rule.After
		}
		if table.Name == "branches" {
			c.Detail += ", remote"
			checks = append(checks, c)
			continue
		}
		files, known := paths[table.Name]
		size, err := sizeOf(files)
		if !known {
			err = errors.New("no home directory")
		}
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

// formatSize returns n bytes in the largest binary unit that keeps the number
// at 1 or more: 512 B, 1.5 KiB, 3.0 MiB.
func formatSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	size, unit := float64(n)/1024, 0
	for size >= 1024 && unit < len(sizeUnits)-1 {
		size, unit = size/1024, unit+1
	}
	return fmt.Sprintf("%.1f %s", size, sizeUnits[unit])
}

// sizeUnits are the binary units of formatSize above the byte.
var sizeUnits = []string{"KiB", "MiB", "GiB", "TiB"}
