package runner

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Fake records commands and answers them from rules; unmatched commands succeed with no output.
type Fake struct {
	mu    sync.Mutex
	rules []fakeRule
	Calls []Cmd
	// Strict makes unmatched commands fail.
	Strict bool
	// DryRun skips mutating commands as Local does: they are recorded, not answered, and reported as skipped.
	DryRun bool
}

type fakeRule struct {
	prefix []string
	fn     func(Cmd) (Output, error)
}

// On answers commands whose argv starts with prefix (space separated); later rules win.
func (f *Fake) On(prefix string, stdout string) *Fake {
	return f.OnFunc(prefix, func(Cmd) (Output, error) { return Output{Stdout: []byte(stdout)}, nil })
}

// Fail makes commands with the prefix exit non-zero.
func (f *Fake) Fail(prefix string, code int, stderr string) *Fake {
	return f.OnFunc(prefix, func(c Cmd) (Output, error) {
		return Output{Code: code, Stderr: []byte(stderr)}, &ExitError{Cmd: c.String(), Code: code, Stderr: stderr}
	})
}

func (f *Fake) OnFunc(prefix string, fn func(Cmd) (Output, error)) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, fakeRule{prefix: strings.Fields(prefix), fn: fn})
	return f
}

func (f *Fake) Run(_ context.Context, c Cmd) (Output, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, c)
	rules := append([]fakeRule(nil), f.rules...)
	dry := f.DryRun
	f.mu.Unlock()
	if dry && c.Mutates {
		return Output{Skipped: true}, nil
	}
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		if len(r.prefix) <= len(c.Argv) && equal(r.prefix, c.Argv[:len(r.prefix)]) {
			return r.fn(c)
		}
	}
	if f.Strict {
		return Output{}, fmt.Errorf("fake: unexpected command %s", c)
	}
	return Output{}, nil
}

func equal(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Commands returns the recorded commands as strings.
func (f *Fake) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.Calls))
	for i, c := range f.Calls {
		out[i] = c.String()
	}
	return out
}

// Mutations returns only the recorded commands that change the system.
func (f *Fake) Mutations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.Calls {
		if c.Mutates {
			out = append(out, c.String())
		}
	}
	return out
}

func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = nil
}
