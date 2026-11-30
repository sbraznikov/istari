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

// NewHookless makes a Hookless harness with the name.
func NewHookless(name string) *Hookless {
	return &Hookless{name: name, Started: make(chan harness.RunSpec, 8)}
}

// RegisterHookless makes a Hookless harness with the name and registers it
// in the process's registry.
func RegisterHookless(name string) *Hookless {
	h := NewHookless(name)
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
