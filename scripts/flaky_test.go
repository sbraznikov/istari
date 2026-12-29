package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// flakyRepo is a throwaway git repository with a Go module whose package p
// has a base commit, for running flaky.sh in.
type flakyRepo struct {
	t   *testing.T
	dir string
}

func newFlakyRepo(t *testing.T) *flakyRepo {
	t.Helper()
	r := &flakyRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	r.write("go.mod", "module example.com/m\n\ngo 1.22\n")
	r.write("p/p.go", "package p\n\nfunc Answer() int { return 42 }\n")
	r.commit("base")
	return r
}

func (r *flakyRepo) write(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *flakyRepo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (r *flakyRepo) commit(message string) {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--no-verify", "-m", message)
}

// flaky runs scripts/flaky.sh in the repository on files and returns its
// combined output and exit code.
func (r *flakyRepo) flaky(t *testing.T, files ...string) (string, int) {
	t.Helper()
	script, err := filepath.Abs("flaky.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, files...)...)
	cmd.Dir = r.dir
	// A BASE of the environment (CI sets the pull request's merge-base) names
	// a commit this repository does not have: the tests diff against HEAD~1.
	cmd.Env = append(os.Environ(), "BASE=HEAD~1")
	out, err := cmd.CombinedOutput()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

const flakyTest = `package p

import "testing"

var runs int

func TestFlaky(t *testing.T) {
	runs++
	if runs%5 == 0 {
		t.Fatalf("run %d failed", runs)
	}
}
`

func TestFlakyShNamesATestOfANewFileThatFailsOnItsFifthRun(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/flaky_test.go", flakyTest)
	r.commit("a flaky test")

	out, code := r.flaky(t, "p/flaky_test.go")

	if code == 0 {
		t.Fatalf("flaky.sh exited 0 on a test that fails 1 time in 5:\n%s", out)
	}
	if !strings.Contains(out, "flaky: TestFlaky failed on run 5 of 20 in ./p") {
		t.Errorf("the output does not name the test and its failing run:\n%s", out)
	}
}

// The checkpoint keeps only the tail of a red check's output, so the names of
// all failing tests come last, after every package's go test output.
func TestFlakyShNamesTheFailingTestsOfAllPackagesAtTheEnd(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/flaky_test.go", flakyTest)
	r.write("q/q.go", "package q\n")
	r.write("q/flaky_test.go", strings.Replace(flakyTest, "package p", "package q", 1))
	r.commit("two flaky tests")

	out, code := r.flaky(t, "p/flaky_test.go", "q/flaky_test.go")

	if code == 0 {
		t.Fatalf("flaky.sh exited 0 on two flaky tests:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{
		"flaky: TestFlaky failed on run 5 of 20 in ./p (4 of 20 runs failed)",
		"flaky: TestFlaky failed on run 5 of 20 in ./q (4 of 20 runs failed)",
	}
	if len(lines) < 2 || lines[len(lines)-2] != want[0] || lines[len(lines)-1] != want[1] {
		t.Errorf("the output does not end with the failing tests of both packages %q:\n%s", want, out)
	}
}

func TestFlakyShRunsOnlyTheTestsAChangedFileChanges(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/p_test.go", `package p

import "testing"

func TestAlwaysFails(t *testing.T) {
	t.Fatal("not changed, so not run")
}

func TestOK(t *testing.T) {
	if Answer() != 42 {
		t.Fatal("wrong answer")
	}
}
`)
	r.commit("base tests")
	r.write("p/p_test.go", `package p

import "testing"

func TestAlwaysFails(t *testing.T) {
	t.Fatal("not changed, so not run")
}

func TestOK(t *testing.T) {
	if got := Answer(); got != 42 {
		t.Fatalf("Answer() = %d, want 42", got)
	}
}
`)
	r.commit("TestOK changed")

	out, code := r.flaky(t, "p/p_test.go")

	if code != 0 {
		t.Fatalf("flaky.sh exited %d, though only TestOK changed:\n%s", code, out)
	}
	if !strings.Contains(out, "-run '^(TestOK)$' ./p") {
		t.Errorf("the output does not show TestOK run alone:\n%s", out)
	}
	if strings.Contains(out, "TestAlwaysFails") {
		t.Errorf("the unchanged TestAlwaysFails was run:\n%s", out)
	}
}

func TestFlakyShRunsAffectedTestsWhenOnlyAHelperChanged(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/p_test.go", `package p

import "testing"

func want() int { return 42 }

func TestAlwaysFails(t *testing.T) {
	t.Fatal("not changed, so not run")
}
`)
	r.commit("base tests")
	r.write("p/p_test.go", `package p

import "testing"

// want is the answer the tests expect.
func want() int {
	return 42
}

func TestAlwaysFails(t *testing.T) {
	t.Fatal("not changed, so not run")
}
`)
	r.commit("a helper changed")

	for name, files := range map[string][]string{"a changed helper": {"p/p_test.go"}, "no files": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, code := r.flaky(t, files...)
			if len(files) > 0 {
				if code == 0 || !strings.Contains(out, "TestAlwaysFails failed on run 1 of 20") {
					t.Errorf("helper change: exit = %d, output = %s, want the affected test to run", code, out)
				}
				return
			}
			if code != 0 || strings.TrimSpace(out) != "flaky: no new or changed tests" {
				t.Errorf("flaky.sh exited %d with:\n%s\nwant 0 with %q", code, out, "flaky: no new or changed tests")
			}
		})
	}
}

func TestFlakyShUsesTheProposalBaseForFirstAndLastSteps(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/first_test.go", "package p\nimport \"testing\"\nfunc TestFirst(t *testing.T) {}\n")
	r.commit("first step")
	r.write("p/last_test.go", "package p\nimport \"testing\"\nfunc TestLast(t *testing.T) {}\n")
	r.commit("last step")
	out, code := r.flaky(t, "--base", "HEAD~2", "p/first_test.go", "p/last_test.go")
	if code != 0 || !strings.Contains(out, "TestFirst|TestLast") || !strings.Contains(out, "-race -count=20") {
		t.Fatalf("exit = %d, output = %s, want both steps with 20 race repetitions", code, out)
	}
}

func TestFlakyShSelectsATestWithAMultilineSignature(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/answer_test.go", "package p\nimport \"testing\"\nfunc TestAnswer(\n t *testing.T,\n) {\n t.Fatal(\"selected test ran\")\n}\n")
	r.commit("multiline test")
	out, code := r.flaky(t, "p/answer_test.go")
	if code == 0 || !strings.Contains(out, "TestAnswer failed on run 1 of 20") {
		t.Fatalf("exit = %d, output = %s, want the multiline test to run", code, out)
	}
}

func TestFlakyShSelectsOnlyTheAddedTestWithATrailingBlankLine(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	base := "package p\nimport \"testing\"\nfunc TestUnchanged(t *testing.T) { t.Fatal(\"unchanged test ran\") }\n"
	r.write("p/answer_test.go", base)
	r.commit("base tests")
	r.write("p/answer_test.go", base+"\nfunc TestAdded(t *testing.T) {\n t.Log(\"added test ran\")\n}\n\n")
	r.commit("added test")
	out, code := r.flaky(t, "p/answer_test.go")
	if code != 0 || !strings.Contains(out, "-run '^(TestAdded)$'") {
		t.Fatalf("exit = %d, output = %s, want only TestAdded", code, out)
	}
}

func TestFlakyShRunsPackageTestsWhenAVariableAfterAOneLineTestChanges(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	base := "package p\nimport \"testing\"\nfunc TestA(t *testing.T) {}\nvar expected = 42\nfunc TestB(t *testing.T) {\n if Answer() != expected { t.Fatal(\"shared variable changed\") }\n}\n"
	r.write("p/answer_test.go", base)
	r.commit("base tests")
	r.write("p/answer_test.go", strings.Replace(base, "expected = 42", "expected = 41", 1))
	r.commit("changed shared variable")
	out, code := r.flaky(t, "p/answer_test.go")
	if code == 0 || !strings.Contains(out, "TestB failed on run 1 of 20") {
		t.Fatalf("exit = %d, output = %s, want the test that uses the shared variable to run", code, out)
	}
}

func TestFlakyShRunsPackageTestsWhenASeparateHelperChanges(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/helper_test.go", "package p\nfunc want() int { return 42 }\n")
	r.write("p/answer_test.go", "package p\nimport \"testing\"\nfunc TestAnswer(t *testing.T) {\n if want() != 42 { t.Fatal(\"helper changed\") }\n}\n")
	r.commit("base tests")
	r.write("p/helper_test.go", "package p\nfunc want() int { return 41 }\n")
	r.commit("changed helper")
	out, code := r.flaky(t, "p/helper_test.go")
	if code == 0 || !strings.Contains(out, "TestAnswer failed on run 1 of 20") {
		t.Fatalf("exit = %d, output = %s, want the package tests to run", code, out)
	}
}

func TestFlakyFollowsSharedHelpersAcrossFiles(t *testing.T) {
	t.Parallel()
	r := newFlakyRepo(t)
	r.write("p/helper_test.go", "package p\ntype sample struct{}\nfunc (sample) value() int {return 1}\n")
	r.write("p/p_test.go", `package p
import "testing"
func indirect() int { return sample{}.value() }
func TestUses(t *testing.T){ _ = indirect() }
func TestIndependent(t *testing.T){t.Fatal("unrelated")}
`)
	r.commit("baseline")
	r.write("p/helper_test.go", "package p\nimport \"strings\"\ntype sample struct{}\nfunc (sample) value() int {return len(strings.TrimSpace(\"abc\"))}\n")
	r.commit("helper")
	out, code := r.flaky(t, "p/helper_test.go")
	if code != 0 || !strings.Contains(out, "^(TestUses)$") {
		t.Fatal(out)
	}
}
