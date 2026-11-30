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

// HookReaderOnly is a harness that reads hook input but does not state that
// it runs the git guard: it has ReadHook and no RunsGuard. Start sends each
// run spec on Started and fails.
type HookReaderOnly struct {
	Hookless
}

// RegisterHookReaderOnly makes a HookReaderOnly harness with the name and
// registers it.
func RegisterHookReaderOnly(name string) *HookReaderOnly {
	h := &HookReaderOnly{Hookless{name: name, Started: make(chan harness.RunSpec, 8)}}
	harness.Register(h)
	return h
}

// ReadHook reads no input: it returns an empty call.
func (h *HookReaderOnly) ReadHook([]byte) (harness.HookCall, error) {
	return harness.HookCall{}, nil
}

// GuardOff is a harness that reads hook input and states that it does not
// run the git guard: its RunsGuard is false. Start sends each run spec on
// Started and fails.
type GuardOff struct {
	HookReaderOnly
}

// RegisterGuardOff makes a GuardOff harness with the name and registers it.
func RegisterGuardOff(name string) *GuardOff {
	h := &GuardOff{HookReaderOnly{Hookless{name: name, Started: make(chan harness.RunSpec, 8)}}}
	harness.Register(h)
	return h
}

// RunsGuard reports whether Start installs RunSpec.Guard: it is always false.
func (h *GuardOff) RunsGuard() bool { return false }
