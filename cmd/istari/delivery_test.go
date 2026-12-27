package main_test

import (
	"os"
	"strings"
	"testing"
)

func TestDeliverySubmitUsesTheRunTokenAndRecordsACandidateWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	implementer := `  echo feature > feature.txt
  "$istari" delivery submit >> "$log" 2>&1 || exit 1
  echo submitted-candidate >> "$log"`
	d, gh, n, log := implementFixture(t, "true", implementer, "\n[delivery]\nmode = \"direct\"\ntarget_branch = \"main\"\n")
	waitFor(t, d, log, "submitted candidate", func() bool {
		data, err := os.ReadFile(log)
		return err == nil && strings.Contains(string(data), "submitted-candidate")
	})
	if pr := findPull(gh); pr != 0 {
		t.Fatalf("pull request = %d, want none", pr)
	}
	var recorded bool
	for _, comment := range gh.Issue(n).Comments {
		if strings.Contains(comment.Body, `"candidate":`) && strings.Contains(comment.Body, `"Mode":"direct"`) {
			recorded = true
		}
	}
	if !recorded {
		t.Fatal("candidate is absent from the tracker journal")
	}
}
