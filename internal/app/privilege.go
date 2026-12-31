package app

import (
	"context"
	"slices"
	"strings"
	"time"

	"msw/internal/engine"
	"msw/internal/resource"
	"msw/internal/runner"
)

var privilegedModules = map[string]bool{
	"system": true, "repos.apt": true, "repos.dnf": true, "repos.copr": true, "repos.enable": true, "repos.release": true,
	"packages.system": true, "users": true, "services": true, "packages.flatpak": true, "packages.flatpak.remote": true,
}

// scopedModules run privileged only for resources whose scope attribute is system.
var scopedModules = map[string]bool{"edits": true, "downloads": true, "scripts": true}

func needsPrivilege(c *resource.Change) bool {
	if c.StateOnly {
		return false
	}
	scope := ""
	if c.Desired != nil {
		scope = c.Desired.Attrs.String("scope")
	} else if c.State != nil {
		scope = c.State.String("scope")
	}
	switch {
	case c.Addr.String() == "packages.brew:@bootstrap":
		return true
	case c.Addr.Module == "files":
		return strings.HasPrefix(c.Addr.ID, "/")
	case privilegedModules[c.Addr.Module]:
		return scope != "user"
	case scopedModules[c.Addr.Module]:
		return scope == "system"
	}
	return false
}

// AcquirePrivilege asks for sudo once when the selected changes (all when only is nil) include system-scope work.
func (s *Session) AcquirePrivilege(ctx context.Context, p *engine.Plan, only map[resource.Address]bool) (release func(), err error) {
	for _, c := range p.Pending() {
		if (only == nil || only[c.Addr]) && needsPrivilege(c) {
			return s.acquire(ctx)
		}
	}
	return func() {}, nil
}

// AcquireFor asks for sudo when force is set or any of the named modules runs privileged commands.
func (s *Session) AcquireFor(ctx context.Context, modules []string, force bool) (release func(), err error) {
	if force || slices.ContainsFunc(modules, func(m string) bool { return privilegedModules[m] }) {
		return s.acquire(ctx)
	}
	return func() {}, nil
}

func (s *Session) acquire(ctx context.Context) (func(), error) {
	if s.Flags.DryRun || s.Facts.Root {
		return func() {}, nil
	}
	if s.sys.Privilege != nil {
		c := s.Config.Config.Privilege
		return s.sys.Privilege(ctx, c.Method, time.Duration(c.Keepalive)*time.Second, s.Interactive())
	}
	if err := s.privilege().Acquire(ctx); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// privilege is shared by up-front acquisition and the runner, which authenticates on demand when a plan-time
// read needs root (dnf4 removal simulation); the session releases it on Close.
func (s *Session) privilege() *runner.Privilege {
	if s.priv == nil {
		c := s.Config.Config.Privilege
		s.priv = &runner.Privilege{Method: c.Method, Keepalive: time.Duration(c.Keepalive) * time.Second, Interactive: s.Interactive(), Hold: s.Status.Hold}
	}
	return s.priv
}
