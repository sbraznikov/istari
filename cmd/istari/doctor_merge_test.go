package main_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// mergeRow runs istari doctor against a daemon of a repository whose merge
// mode is mode and whose main branch has the ruleset; app configures the
// GitHub App 4242. It returns the merge row of the output and the exit code.
func mergeRow(t *testing.T, mode string, app bool, ruleset githubtest.Ruleset) (string, int) {
	t.Helper()
	gh := githubtest.New(t)
	gh.AddRuleset(ruleset)
	dataDir := newDataDir(t)
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[defaults.merge]\nmode = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, mode, githubtest.Repo)
	if app {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		pemPath := filepath.Join(t.TempDir(), "app.pem")
		if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
			t.Fatal(err)
		}
		gh.EnableApp(4242, &key.PublicKey, 77)
		cfg += fmt.Sprintf("\n[github_app]\napp_id = 4242\nprivate_key = %q\n", pemPath)
	}
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ghDir, _, _ := strings.Cut(fakeGH(t, gh.Token), string(os.PathListSeparator))
	d := startSteppedDaemon(t, dataDir, config, "PATH="+ghDir+string(os.PathListSeparator)+"/usr/bin:/bin", "GITHUB_API_URL="+gh.URL)
	out, stderr, code := d.cli(t, "doctor")
	for _, line := range strings.Split(out+stderr, "\n") {
		if strings.HasPrefix(line, "merge "+githubtest.Repo) {
			return line, code
		}
	}
	t.Fatalf("doctor shows no merge row of %s:\n%s%s", githubtest.Repo, out, stderr)
	return "", code
}

func TestDoctorFailsAnAutoMergeModeThatABranchRuleRequiringAReviewContradicts(t *testing.T) {
	t.Parallel()
	rule := githubtest.Ruleset{ID: 9, Name: "main rules", Branch: "main", Approvals: 1}
	row, code := mergeRow(t, "auto", false, rule)
	for _, want := range []string{"FAIL", "auto", `ruleset "main rules" requires 1 approving review`} {
		if !strings.Contains(row, want) {
			t.Errorf("merge row lacks %q: %s", want, row)
		}
	}
	if code == 0 {
		t.Errorf("doctor exited 0 with a failed merge row")
	}
}

func TestDoctorAcceptsAReviewRuleInAfterApprovalModeAndWhenTheAppBypassesItInAutoMode(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mode string
		app  bool
		rule githubtest.Ruleset
	}{
		"after_approval":         {"after_approval", false, githubtest.Ruleset{ID: 9, Name: "main rules", Branch: "main", Approvals: 1}},
		"auto, the app bypasses": {"auto", true, githubtest.Ruleset{ID: 9, Name: "main rules", Branch: "main", Approvals: 1, BypassApps: []int64{4242}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			row, _ := mergeRow(t, tc.mode, tc.app, tc.rule)
			for _, want := range []string{" ok ", tc.mode, `ruleset "main rules" requires 1 approving review`} {
				if !strings.Contains(row, want) {
					t.Errorf("merge row lacks %q: %s", want, row)
				}
			}
		})
	}
}
