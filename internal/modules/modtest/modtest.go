// Package modtest runs modules through the real planner and applier against a temp home and a fake runner.
package modtest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
)

// Secrets is a fake secret handler: SOPS files are "SOPS:<hex>", the HMAC key is fixed.
type Secrets struct {
	Added []string
}

func (s *Secrets) IsSops(_ string, data []byte) bool { return bytes.HasPrefix(data, []byte("SOPS:")) }

func (s *Secrets) DecryptFile(_ string, data []byte) ([]byte, error) {
	return hex.DecodeString(strings.TrimSpace(string(data[len("SOPS:"):])))
}

func (s *Secrets) HMAC(data []byte) (string, bool) {
	mac := hmac.New(sha256.New, []byte("machine-key"))
	mac.Write(data)
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)), true
}

func (s *Secrets) AddSensitive(v string) { s.Added = append(s.Added, v) }

type Harness struct {
	T        *testing.T
	Repo     string
	Home     string
	StateDir string
	Fake     *runner.Fake
	// Run replaces the fake runner, for tests that run real commands.
	Run      runner.Runner
	Store    *state.Store
	Secrets  *Secrets
	Opts     modules.Options
	Facts    facts.Facts
	Mods     func() []modules.Module
	Resolver spec.SecretResolver
	// Setup adjusts the runtime of each run.
	Setup func(rt *modules.Runtime)
	// Last is the runtime of the last plan.
	Last *modules.Runtime
}

func New(t *testing.T, mods func() []modules.Module) *Harness {
	root := t.TempDir()
	h := &Harness{
		T:        t,
		Repo:     filepath.Join(root, "repo"),
		Home:     filepath.Join(root, "home"),
		StateDir: filepath.Join(root, "state"),
		Fake:     &runner.Fake{},
		Secrets:  &Secrets{},
		Mods:     mods,
	}
	for _, d := range []string{h.Repo, h.Home, h.StateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.Facts = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: h.Home, SystemPM: "apt", MachineID: "sha256:m", UID: 1000}
	h.Store = &state.Store{Path: filepath.Join(h.Repo, "debian.state.yaml")}
	return h
}

// Write creates a file under the repo and returns its path.
func (h *Harness) Write(rel, body string) string {
	h.T.Helper()
	return WriteFile(h.T, filepath.Join(h.Repo, filepath.FromSlash(rel)), body)
}

// WriteFile creates a file and its parents.
func WriteFile(t *testing.T, p, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// HomePath is an absolute path under the fake home.
func (h *Harness) HomePath(rel string) string { return filepath.Join(h.Home, filepath.FromSlash(rel)) }

func (h *Harness) Spec(body string) {
	h.T.Helper()
	h.Write("debian.yaml", "---\nkind: \"spec\"\nversion: 1\n"+body)
}

func (h *Harness) Engine() (*engine.Engine, error) {
	s, err := spec.Load(context.Background(), filepath.Join(h.Repo, "debian.yaml"), spec.Options{Facts: h.Facts, SecretResolver: h.Resolver, Env: func(string) (string, bool) { return "", false }})
	if err != nil {
		return nil, err
	}
	if is := spec.Validate(s, h.Facts); is.HasErrors() {
		return nil, is.Err()
	}
	st, err := h.Store.Load("debian.yaml")
	if err != nil {
		return nil, err
	}
	var run runner.Runner = h.Fake
	if h.Run != nil {
		run = h.Run
	}
	rt := &modules.Runtime{Facts: h.Facts, Spec: s, Run: run, State: st, Opts: h.Opts, Secrets: h.Secrets, StateDir: h.StateDir, StatePath: h.Store.Path}
	if h.Setup != nil {
		h.Setup(rt)
	}
	h.Last = rt
	return &engine.Engine{RT: rt, Modules: h.Mods(), State: st}, nil
}

func (h *Harness) PlanErr() (*engine.Engine, *engine.Plan, error) {
	e, err := h.Engine()
	if err != nil {
		return nil, nil, err
	}
	p, err := e.Plan(context.Background())
	return e, p, err
}

func (h *Harness) Plan() *engine.Plan {
	h.T.Helper()
	_, p, err := h.PlanErr()
	if err != nil {
		h.T.Fatal(err)
	}
	return p
}

// ApplyErr plans and applies, returning the report error.
func (h *Harness) ApplyErr() (*engine.Plan, error) {
	h.T.Helper()
	e, p, err := h.PlanErr()
	if err != nil {
		return p, err
	}
	rep, err := e.Apply(context.Background(), p, h.Store, nil, nil)
	if err != nil {
		return p, err
	}
	return p, rep.Err()
}

func (h *Harness) Apply() *engine.Plan {
	h.T.Helper()
	p, err := h.ApplyErr()
	if err != nil {
		h.T.Fatal(err)
	}
	return p
}

// State reads the state file as it is on disk.
func (h *Harness) State() *state.State {
	h.T.Helper()
	st, err := (&state.Store{Path: h.Store.Path}).Load("debian.yaml")
	if err != nil {
		h.T.Fatal(err)
	}
	return st
}

// Attrs returns the state record of an address.
func (h *Harness) Attrs(addr string) resource.Attrs {
	h.T.Helper()
	a, err := resource.ParseAddress(addr)
	if err != nil {
		h.T.Fatal(err)
	}
	st, _ := h.State().Get(a)
	return st
}

// Change returns the planned change of an address.
func Change(t *testing.T, p *engine.Plan, addr string) *resource.Change {
	t.Helper()
	a, err := resource.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	c := p.ByAddr[a]
	if c == nil {
		t.Fatalf("no change for %s; plan:\n%s", addr, Summary(p))
	}
	return c
}

// Summary lists the planned changes that are not no-ops, one "action addr" per line.
func Summary(p *engine.Plan) string {
	var out []string
	for _, c := range p.Changes {
		if c.Action != resource.Noop {
			out = append(out, fmt.Sprintf("%s %s", c.Action, c.Addr))
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// Time is a fixed clock for state timestamps.
var Time = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
