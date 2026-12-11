package codex_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/harness/codex"
)

func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestARunPassesItsSettingsAndReportsEvents(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), ".local", "worktree")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	binary := script(t, `printf '%s\n' "$@" > "$ISTARI_CAPTURE/args"
cat > "$ISTARI_CAPTURE/brief"
cat "$CODEX_HOME/hooks.json" > "$ISTARI_CAPTURE/hooks"
printf '%s' "$ISTARI_ROLE" > "$ISTARI_CAPTURE/role"
printf '%s' "${GH_TOKEN-unset}" > "$ISTARI_CAPTURE/secret"
printf '%s\n' '{"type":"thread.started","thread_id":"session-1"}' '{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"done"}}' '{"type":"item.started","item":{"id":"t1","type":"command_execution","command":"git diff"}}' '{"type":"item.started","item":{"id":"f1","type":"file_change","changes":[{"path":"a.go","kind":"update"}]}}' '{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}'
`)
	h := codex.New(codex.Options{AuthDir: t.TempDir(), Binary: binary})
	spec := harness.RunSpec{Workdir: dir, Brief: "the ticket", Instructions: "the role", Model: "gpt-6.1-sol", ReasoningEffort: "medium", Guard: "istari hook git-guard", Env: map[string]string{"ISTARI_CAPTURE": dir, "ISTARI_ROLE": "planner"}}
	s, err := h.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	var events []harness.Event
	for e := range s.Events() {
		events = append(events, e)
	}
	result, err := s.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 || result.Failed || result.SessionID != "session-1" {
		t.Fatalf("result = %+v", result)
	}
	if result.Usage.InputTokens != 80 || result.Usage.CacheReadTokens != 20 || result.Usage.OutputTokens != 10 {
		t.Errorf("usage = %+v, want 80 input, 20 cached, 10 output", result.Usage)
	}
	if result.Usage.CostUSD != .000262 {
		t.Errorf("cost = %v, want 0.000262", result.Usage.CostUSD)
	}
	if len(events) != 4 || events[0].Text != "done" || events[1].Tool != "Bash" || events[2].Tool != "Edit" || events[3].Kind != harness.EventUsage {
		t.Errorf("events = %+v", events)
	}
	var input struct {
		Item struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"item"`
	}
	if len(events) < 2 {
		t.Fatal("no tool event")
	}
	if err := json.Unmarshal(events[1].ToolInput, &input); err != nil {
		t.Fatal(err)
	}
	if input.Item.Type != "command_execution" || input.Item.Command != "git diff" {
		t.Errorf("raw tool input = %+v, want the original event", input)
	}

	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	args := strings.Split(read("args"), "\n")
	if !slices.Contains(args, `projects={"`+dir+`"={trust_level="untrusted"}}`) {
		t.Errorf("arguments lack a projects table with the complete path: %q", args)
	}
	for _, value := range []string{"exec", "--json", "--ignore-user-config", "--dangerously-bypass-hook-trust", "gpt-6.1-sol", `model_reasoning_effort="medium"`} {
		if !slices.Contains(args, value) {
			t.Errorf("arguments lack %q: %q", value, args)
		}
	}
	if !strings.Contains(read("hooks"), "PreToolUse") || !strings.Contains(read("hooks"), "PostModelRequest") {
		t.Errorf("arguments lack hooks: %q", args)
	}
	if read("brief") != "the ticket" || read("role") != "planner" || read("secret") != "unset" {
		t.Error("run input or environment differs")
	}
}

func TestAUsageLimitIsReportedWithoutASuccess(t *testing.T) {
	t.Parallel()
	h := codex.New(codex.Options{AuthDir: t.TempDir(), Binary: script(t, `echo '{"type":"thread.started","thread_id":"limited"}'
echo '{"type":"turn.failed","error":{"message":"You have hit your usage limit. Try again later."}}'
exit 1
`)})
	s, err := h.Start(t.Context(), harness.RunSpec{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var limited bool
	for e := range s.Events() {
		limited = limited || e.Kind == harness.EventUsageLimit
	}
	r, err := s.Wait()
	if err != nil || !r.Failed || !limited || r.ExitCode != 1 {
		t.Errorf("result=%+v, limit=%v, error=%v", r, limited, err)
	}
}

func TestStoppingARunEndsItsProcessGroup(t *testing.T) {
	t.Parallel()
	h := codex.New(codex.Options{AuthDir: t.TempDir(), Binary: script(t, `echo '{"type":"thread.started","thread_id":"running"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"started"}}'
sleep 60 &
wait
`)})
	s, err := h.Start(t.Context(), harness.RunSpec{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	<-s.Events()
	if err := s.Stop(time.Second); err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	r, err := s.Wait()
	if err != nil || r.ExitCode == 0 {
		t.Errorf("result=%+v, error=%v", r, err)
	}
}

func TestTheGuardReadsShellAndPatchCallsWithInheritedRunPermissions(t *testing.T) {
	t.Parallel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	policy, err := json.Marshal(harness.Permissions{WriteWorktree: true, Commands: []harness.Command{{Words: "git diff"}}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestTheGuardReadsShellAndPatchCalls$")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(value string) bool {
		return strings.HasPrefix(value, "ISTARI_CODEX_PERMISSIONS=") || strings.HasPrefix(value, "ISTARI_WORKTREE=")
	})
	cmd.Env = append(cmd.Env, "ISTARI_CODEX_PERMISSIONS="+string(policy), "ISTARI_WORKTREE="+work)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("guard test with inherited run permissions: %v\n%s", err, output)
	}
}

func TestTheGuardReadsShellAndPatchCalls(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_CODEX_PERMISSIONS.
	t.Setenv("ISTARI_CODEX_PERMISSIONS", "")
	h := codex.New(codex.Options{})
	for _, tc := range []struct {
		input   string
		command string
		paths   []string
	}{
		{`{"tool_name":"Bash","cwd":"/work","tool_input":{"command":"git diff"}}`, "git diff", nil},
		{`{"tool_name":"apply_patch","cwd":"/work","tool_input":{"command":"*** Begin Patch\n*** Update File: a.go\n@@\n-old\n+new\n*** Move to: b.go\n*** Add File: c.go\n+x\n*** End Patch"}}`, "", []string{"a.go", "b.go", "c.go"}},
	} {
		call, err := h.ReadHook([]byte(tc.input))
		if err != nil {
			t.Fatal(err)
		}
		if call.Cwd != "/work" || call.Command != tc.command || !slices.Equal(call.Paths, tc.paths) {
			t.Errorf("call=%+v, want command %q, paths %v", call, tc.command, tc.paths)
		}
	}
	if err := harness.CheckGuard(h); err != nil {
		t.Fatal(err)
	}
}

func TestHookPermissionsRefuseUnlistedCommandsAndTools(t *testing.T) {
	// Not parallel: sets the hook process environment.
	policy, _ := json.Marshal(harness.Permissions{Commands: []harness.Command{{Words: "istari"}, {Words: "git diff"}, {Words: "git fetch origin main", Exact: true}}})
	t.Setenv("ISTARI_CODEX_PERMISSIONS", string(policy))
	h := codex.New(codex.Options{})
	for _, command := range []string{"git diff --stat", "istari complete", "git fetch origin main", "cat README.md", "rg -n foo ."} {
		raw, _ := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": command}})
		if _, err := h.ReadHook(raw); err != nil {
			t.Errorf("allowed %q: %v", command, err)
		}
	}
	for _, command := range []string{"git push", "git fetch origin main extra", "cat README.md > other", "git diff $(git push)", "sh -c 'git diff'", "rg --pre=sh foo", "istari complete; curl example.com"} {
		raw, _ := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": command}})
		if _, err := h.ReadHook(raw); err == nil {
			t.Errorf("command %q was allowed", command)
		}
	}
	if _, err := h.ReadHook([]byte(`{"tool_name":"mcp__external__write"}`)); err == nil {
		t.Error("unknown tool was allowed")
	}
}

func TestAUsageHookReportsCostBeforeTheRunEnds(t *testing.T) {
	t.Parallel()
	h := codex.New(codex.Options{AuthDir: t.TempDir(), Binary: script(t, `echo '{"type":"thread.started","thread_id":"usage"}'
printf '%s\n' '{"token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}' >> "$ISTARI_CODEX_USAGE"
sleep 60
`)})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := h.Start(ctx, harness.RunSpec{Workdir: t.TempDir(), Model: "gpt-6.1-sol"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-s.Events():
		if e.Kind != harness.EventUsage || e.Usage.CostUSD != .000262 {
			t.Errorf("event=%+v, want live usage", e)
		}
	case <-ctx.Done():
		t.Error("no usage before the run ended")
	}
	if err := s.Stop(time.Second); err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	r, err := s.Wait()
	if err != nil || r.Usage.CostUSD != .000262 {
		t.Errorf("result=%+v, error=%v", r, err)
	}
}

func TestPatchPermissionsRefusePathsOutsideTheWorktree(t *testing.T) {
	// Not parallel: sets the hook process environment.
	work := t.TempDir()
	t.Setenv("ISTARI_WORKTREE", work)
	policy, _ := json.Marshal(harness.Permissions{WriteWorktree: true})
	t.Setenv("ISTARI_CODEX_PERMISSIONS", string(policy))
	h := codex.New(codex.Options{})
	for _, path := range []string{"../outside", ".git/config"} {
		raw, _ := json.Marshal(map[string]any{"tool_name": "apply_patch", "cwd": work, "tool_input": map[string]string{"command": "*** Begin Patch\n*** Add File: " + path + "\n+x\n*** End Patch"}})
		if _, err := h.ReadHook(raw); err == nil {
			t.Errorf("patch of %q was allowed", path)
		}
	}
}

func TestAnExitBeforeTheSessionStartsIsAStartError(t *testing.T) {
	t.Parallel()
	h := codex.New(codex.Options{AuthDir: t.TempDir(), Binary: script(t, "echo 'Error: invalid configuration' >&2\nexit 1\n")})
	s, err := h.Start(t.Context(), harness.RunSpec{Workdir: t.TempDir()})
	if err == nil {
		for range s.Events() {
		}
		if _, waitErr := s.Wait(); waitErr != nil {
			t.Fatal(waitErr)
		}
		t.Fatal("Start succeeded, want a start error")
	}
	if !strings.Contains(err.Error(), "invalid configuration") {
		t.Errorf("error=%v, want the CLI diagnostic", err)
	}
}
