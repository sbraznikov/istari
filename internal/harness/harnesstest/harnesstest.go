// Package harnesstest holds test doubles of package harness.
package harnesstest

import (
	"context"
	"errors"

	"github.com/sbraznikov/istari/internal/harness"
)

// Hookless is a harness that can run here but cannot run the git guard: it
// has no ReadHook. Start sends each run spec on Started and fails.
type Hookless struct {
	name    string
	Started chan harness.RunSpec
}

// RegisterHookless makes a Hookless harness with the name and registers it.
func RegisterHookless(name string) *Hookless {
	h := &Hookless{name: name, Started: make(chan harness.RunSpec, 8)}
	harness.Register(h)
	return h
}

// Name returns the name the harness was registered with.
func (h *Hookless) Name() string { return h.name }

// Check finds no problem: the harness can run here.
func (h *Hookless) Check(context.Context) error { return nil }

// Start records spec on Started and starts no session.
func (h *Hookless) Start(_ context.Context, spec harness.RunSpec) (harness.Session, error) {
	select {
	case h.Started <- spec:
	default:
	}
	return nil, errors.New("harnesstest: the hookless harness runs no session")
}
