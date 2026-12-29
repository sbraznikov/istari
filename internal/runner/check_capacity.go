package runner

import (
	"context"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

// The scheduler limits processes across proposals. Never wait for a class
// while holding a machine slot. A long flaky run leaves room for fast checks.
type checkCapacity struct {
	once                                 sync.Once
	all, light, tests, full, race, flaky chan struct{}
	tickets                              sync.Map
}

func (c *checkCapacity) init() {
	n := min(4, runtime.GOMAXPROCS(0))
	mem := debug.SetMemoryLimit(-1)
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output(); err == nil {
			if physical, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
				mem = min(mem, physical)
			}
		}
	}
	c.all = make(chan struct{}, max(1, min(n, int(mem>>31))))
	c.light = make(chan struct{}, 4)
	c.tests = make(chan struct{}, 2)
	c.full = make(chan struct{}, 2)
	c.race = make(chan struct{}, 1)
	c.flaky = make(chan struct{}, 1)
}

func (c *checkCapacity) reserve(ctx context.Context, name string) (func(), error) {
	c.once.Do(c.init)
	class := c.light
	switch name {
	case "test", "verify_red", "optimization":
		class = c.tests
	case "full":
		class = c.full
	case "race":
		class = c.race
	case "flaky":
		class = c.flaky
	}
	select {
	case class <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case c.all <- struct{}{}:
		return func() { <-c.all; <-class }, nil
	case <-ctx.Done():
		<-class
		return nil, ctx.Err()
	}
}

func (c *checkCapacity) lock(ctx context.Context, ticket string) (func(), error) {
	value, _ := c.tickets.LoadOrStore(ticket, make(chan struct{}, 1))
	gate := value.(chan struct{})
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *checkCapacity) baseline(ctx context.Context, ticket, name string) (func(), error) {
	unlock, err := c.lock(ctx, ticket)
	if err != nil {
		return nil, err
	}
	release, err := c.reserve(ctx, name)
	if err != nil {
		unlock()
		return nil, err
	}
	return func() { release(); unlock() }, nil
}
