package pipeline_test

import (
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/pipeline"
)

func TestRepeatedChecksUseMeasuredTimeWithinBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		seconds float64
		want    time.Duration
	}{{"full", 60, 10 * time.Minute}, {"flaky", 0, 10 * time.Minute}, {"flaky", 60, 25 * time.Minute}, {"flaky", 600, 40 * time.Minute}} {
		if got := (pipeline.Check{Name: tc.name}).Limit(tc.seconds); got != tc.want {
			t.Errorf("%s (%f) limit = %v, want %v", tc.name, tc.seconds, got, tc.want)
		}
	}
}
