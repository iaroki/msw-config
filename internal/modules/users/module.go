// Package users manages group membership and login shells of existing accounts.
package users

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
)

const Module = "users"

// Resource kinds, the middle segment of users:<user>/<kind>[/<name>].
const (
	KindGroup       = "group"
	KindShell       = "shell"
	KindRemoveGroup = "remove_group"
)

const pkgModule = "packages.system"

// Data is one desired membership, absence or shell.
type Data struct {
	User string
	Kind string
	// Name is the group, or the shell path.
	Name string
}

type Mod struct {
	modules.Base
	// Root prefixes host files read directly (/etc/shells, shell binaries); empty means "/".
	Root string

	inv      *modules.Inventory
	accounts map[string]*account
	groups   map[string]bool
	shells   map[string]bool
}

type account struct {
	Exists bool
	Groups map[string]bool
	Shell  string
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankUsers }

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "needs Linux, not " + rt.Facts.OS
	}
	return true, ""
}

func addr(user, kind, name string) resource.Address {
	if kind == KindShell {
		return resource.Addr(Module, user+"/"+KindShell)
	}
	return resource.Addr(Module, user+"/"+kind+"/"+name)
}

func parseID(id string) (user, kind, name string, ok bool) {
	parts := strings.SplitN(id, "/", 3)
	switch {
	case len(parts) == 2 && parts[1] == KindShell:
		return parts[0], KindShell, "", parts[0] != ""
	case len(parts) == 3 && (parts[1] == KindGroup || parts[1] == KindRemoveGroup):
		return parts[0], parts[1], parts[2], parts[0] != "" && parts[2] != ""
	}
	return "", "", "", false
}

func pkgAddr(name string) resource.Address { return resource.Addr(pkgModule, name) }

func (m *Mod) path(p string) string { return filepath.Join(m.Root, p) }

func parseRequires(rs []string) ([]resource.Address, error) {
	var out []resource.Address
	for _, r := range rs {
		a, err := resource.ParseAddress(r)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, u := range rt.Spec.Users {
		common, err := parseRequires(u.Requires)
		if err != nil {
			return nil, fmt.Errorf("users.%s: %w", u.Name, err)
		}
		if u.Shell != "" {
			ds.Resources = append(ds.Resources, &resource.Desired{
				Addr: addr(u.Name, KindShell, ""), Attrs: resource.Attrs{"shell": u.Shell},
				Data: &Data{User: u.Name, Kind: KindShell, Name: u.Shell}, Requires: common, Pos: u.Pos,
			})
		}
		member := map[string]bool{}
		for _, g := range u.Groups {
			reqs, err := parseRequires(g.Requires)
			if err != nil {
				return nil, fmt.Errorf("users.%s.groups.%s: %w", u.Name, g.Name, err)
			}
			member[g.Name] = true
			ds.Resources = append(ds.Resources, &resource.Desired{
				Addr: addr(u.Name, KindGroup, g.Name), Attrs: resource.Attrs{"member": true},
				Data: &Data{User: u.Name, Kind: KindGroup, Name: g.Name}, Requires: append(append([]resource.Address(nil), common...), reqs...), Pos: g.Pos,
			})
		}
		for _, g := range u.RemoveGroups {
			if member[g] {
				return nil, fmt.Errorf("users.%s: group %s is in both groups and remove_groups", u.Name, g)
			}
			ds.Resources = append(ds.Resources, &resource.Desired{
				Addr: addr(u.Name, KindRemoveGroup, g), Attrs: resource.Attrs{"member": false},
				Data: &Data{User: u.Name, Kind: KindRemoveGroup, Name: g}, Requires: common, Pos: u.Pos,
			})
		}
	}
	return ds, nil
}

// inferred is the package named like the group or the shell binary, when the spec installs it.
func inferred(inv *modules.Inventory, d *Data) resource.Address {
	var p resource.Address
	switch d.Kind {
	case KindGroup:
		p = pkgAddr(d.Name)
	case KindShell:
		p = pkgAddr(path.Base(d.Name))
	default:
		return resource.Address{}
	}
	if inv != nil && inv.Has(p) {
		return p
	}
	return resource.Address{}
}

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	m.inv = inv
	var edges []graph.Edge
	for _, a := range inv.InModule(Module) {
		if d := inv.Desired[a]; d != nil {
			data := d.Data.(*Data)
			if p := inferred(inv, data); !p.IsZero() {
				reason := "inferred: same name"
				if data.Kind == KindShell {
					reason = "inferred: shell binary"
				}
				edges = append(edges, graph.Edge{From: a, To: p, Kind: graph.Hard, Reason: reason})
			}
			continue
		}
		// A shell restore must run before the package that ships the current shell goes away.
		if _, kind, _, ok := parseID(a.ID); ok && kind == KindShell {
			if v := inv.State[a].String("value"); v != "" && inv.Has(pkgAddr(path.Base(v))) {
				edges = append(edges, graph.Edge{From: a, To: pkgAddr(path.Base(v)), Kind: graph.Order, Reason: "inferred: shell binary (state)"})
			}
		}
	}
	return edges
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	m.accounts, m.groups = map[string]*account{}, map[string]bool{}
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	var groups []string
	seenGroup := map[string]bool{}
	for _, a := range q.Addrs {
		user, kind, name, ok := parseID(a.ID)
		if !ok {
			continue
		}
		if _, done := m.accounts[user]; !done {
			acct, err := m.account(ctx, rt, user)
			if err != nil {
				return nil, err
			}
			m.accounts[user] = acct
		}
		if kind != KindShell && !seenGroup[name] {
			seenGroup[name] = true
			groups = append(groups, name)
		}
	}
	if len(groups) > 0 {
		sort.Strings(groups)
		found, err := m.lookupGroups(ctx, rt, groups)
		if err != nil {
			return nil, err
		}
		m.groups = found
	}
	m.shells = m.readShells()
	for _, a := range q.Addrs {
		user, kind, name, ok := parseID(a.ID)
		if !ok {
			obs.Live[a] = &resource.Live{}
			continue
		}
		acct := m.accounts[user]
		switch kind {
		case KindShell:
			obs.Live[a] = &resource.Live{Exists: acct.Exists, Attrs: resource.Attrs{"shell": acct.Shell}}
		default:
			member := acct.Groups[name]
			obs.Live[a] = &resource.Live{Exists: member, Attrs: resource.Attrs{"member": member}}
		}
	}
	return obs, nil
}

func isExit(err error) bool {
	var ee *runner.ExitError
	return errors.As(err, &ee)
}

func (m *Mod) account(ctx context.Context, rt *modules.Runtime, user string) (*account, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"id", "-nG", user}})
	if err != nil {
		if isExit(err) {
			return &account{Groups: map[string]bool{}}, nil
		}
		return nil, err
	}
	acct := &account{Exists: true, Groups: map[string]bool{}}
	for _, g := range strings.Fields(string(out.Stdout)) {
		acct.Groups[g] = true
	}
	out, err = rt.Cmd(ctx, runner.Cmd{Argv: []string{"getent", "passwd", user}})
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSpace(string(out.Stdout)), ":")
	if len(f) >= 7 {
		acct.Shell = f[6]
	}
	return acct, nil
}

// lookupGroups reports which groups exist; getent exits 2 when some are missing.
func (m *Mod) lookupGroups(ctx context.Context, rt *modules.Runtime, names []string) (map[string]bool, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: append([]string{"getent", "group"}, names...)})
	if err != nil && !isExit(err) {
		return nil, err
	}
	found := map[string]bool{}
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		if name, _, ok := strings.Cut(line, ":"); ok && name != "" {
			found[name] = true
		}
	}
	return found, nil
}

func (m *Mod) readShells() map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(m.path("/etc/shells"))
	if err != nil {
		return out
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out[line] = true
		}
	}
	return out
}

func (m *Mod) binaryExists(p string) bool {
	st, err := os.Stat(m.path(p))
	return err == nil && !st.IsDir()
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	user, kind, name, ok := parseID(it.Addr.ID)
	if !ok {
		if it.Desired != nil {
			return nil, fmt.Errorf("%q is not a users address", it.Addr.ID)
		}
		return modules.ThreeWay(it, true, nil), nil
	}
	acct := m.accounts[user]
	if acct == nil {
		acct = &account{Groups: map[string]bool{}}
	}
	if it.Desired == nil {
		return m.planDropped(it, acct, kind, name), nil
	}
	if !acct.Exists {
		return nil, fmt.Errorf("user %q does not exist; msw does not create users", user)
	}
	switch kind {
	case KindGroup:
		return m.planGroup(rt, it, user, name)
	case KindRemoveGroup:
		absent := *it
		absent.Absent = true
		c := modules.ThreeWay(&absent, true, nil)
		if c.Action == resource.Remove {
			c.Detail = "remove " + user + " from " + name
			c.Reason = "listed in remove_groups"
		}
		return c, nil
	default:
		return m.planShell(rt, it, acct)
	}
}

func (m *Mod) planDropped(it *modules.PlanItem, acct *account, kind, name string) *resource.Change {
	c := modules.ThreeWay(it, true, nil)
	if c.Action != resource.Delete {
		return c
	}
	forget := func(detail string) *resource.Change {
		c.Action, c.Label, c.StateOnly, c.Detail = resource.Forget, "forget", true, detail
		return c
	}
	if kind != KindShell {
		return forget("removed from spec; membership in " + name + " kept")
	}
	prev, cur := it.State.String("previous"), acct.Shell
	switch {
	case prev == "" || prev == cur:
		return forget("removed from spec; shell kept")
	case cur != it.State.String("value"):
		return forget("removed from spec; shell changed outside msw, kept")
	case !m.binaryExists(prev) || !m.shells[prev]:
		return forget("removed from spec; previous shell " + prev + " is gone, kept " + cur)
	}
	c.Label, c.Detail = "restore", cur+" -> "+prev
	return c
}

func (m *Mod) planGroup(rt *modules.Runtime, it *modules.PlanItem, user, group string) (*resource.Change, error) {
	member := it.Live.Exists
	deferred := false
	if !member && !m.groups[group] {
		var err error
		what := fmt.Sprintf("group %q", group)
		if deferred, err = m.provided(rt, it.Desired, what, groupHint(rt, group)); err != nil {
			return nil, err
		}
	}
	var diff []resource.AttrDiff
	if !member {
		diff = append(diff, resource.AttrDiff{Name: "member", Old: "false", New: "true"})
	}
	c := modules.ThreeWay(it, member, diff)
	switch c.Action {
	case resource.Create, resource.Recreate:
		c.Label, c.Detail = "add", "add "+user+" to "+group
	case resource.Adopt:
		c.Detail = "already a member"
		c.NewState = resource.Attrs{"origin": "adopted"}
	}
	if deferred {
		c.Deferred = append(c.Deferred, fmt.Sprintf("group %s exists", group))
	}
	return c, nil
}

func (m *Mod) planShell(rt *modules.Runtime, it *modules.PlanItem, acct *account) (*resource.Change, error) {
	want := it.Desired.Data.(*Data).Name
	cur := acct.Shell
	deferred := false
	if cur != want {
		if !m.binaryExists(want) {
			var err error
			what := "shell " + want
			hint := fmt.Sprintf("Add %q to packages.system.", path.Base(want))
			if deferred, err = m.provided(rt, it.Desired, what, hint); err != nil {
				return nil, err
			}
		}
		if !deferred && !m.shells[want] {
			return nil, fmt.Errorf("shell %s is not listed in /etc/shells", want)
		}
	}
	var diff []resource.AttrDiff
	if cur != want {
		diff = append(diff, resource.AttrDiff{Name: "shell", Old: cur, New: want})
	}
	c := modules.ThreeWay(it, cur == want, diff)
	switch c.Action {
	case resource.Update, resource.Create, resource.Recreate:
		c.Label, c.Detail = "set", cur+" -> "+want
		if it.InState && it.State.String("value") != cur {
			c.Drift = true
		}
	case resource.Adopt:
		c.Detail = "already " + want
		c.NewState = shellState(it.State, cur, want)
	}
	if deferred {
		c.Deferred = append(c.Deferred, "shell "+want+" is installed and listed in /etc/shells")
	}
	return c, nil
}

func shellState(st resource.Attrs, cur, want string) resource.Attrs {
	prev := cur
	if _, ok := st["previous"]; ok {
		prev = st.String("previous")
	}
	return resource.Attrs{"value": want, "previous": prev}
}

// provided decides what a missing group or shell means: deferred while a provider is pending, an error otherwise.
func (m *Mod) provided(rt *modules.Runtime, d *resource.Desired, what, hint string) (bool, error) {
	var providers []resource.Address
	if p := inferred(m.inv, d.Data.(*Data)); !p.IsZero() {
		providers = append(providers, p)
	}
	providers = append(providers, d.Requires...)
	if len(providers) == 0 {
		return false, fmt.Errorf("%s does not exist and nothing in the spec provides it.\n    %s", what, hint)
	}
	for _, p := range providers {
		if rt.WillProvide(m.inv, p) {
			return true, nil
		}
	}
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.String()
	}
	return false, fmt.Errorf("%s does not exist, and %s did not create it", what, strings.Join(names, ", "))
}

// pendingProvider reports whether a provider may still create something before this resource applies.
// knownGroups maps groups to the Debian package that creates them, for hints.
var knownGroups = map[string]string{
	"libvirt":   "libvirt-daemon-system",
	"docker":    "docker.io",
	"wireshark": "wireshark-common",
}

func groupHint(rt *modules.Runtime, group string) string {
	if p, ok := knownGroups[group]; ok && rt.Facts.Is("debian") {
		return fmt.Sprintf("Add requires: %q.", pkgModule+":"+p)
	}
	return fmt.Sprintf("Add requires: %q with the package that creates it.", pkgModule+":<package>")
}

func (m *Mod) Precheck(ctx context.Context, rt *modules.Runtime, c *resource.Change) error {
	_, kind, name, ok := parseID(c.Addr.ID)
	if !ok || c.Desired == nil {
		return nil
	}
	switch kind {
	case KindGroup:
		found, err := m.lookupGroups(ctx, rt, []string{name})
		if err != nil {
			return err
		}
		if !found[name] {
			return fmt.Errorf("group %q still does not exist after its dependencies applied", name)
		}
	case KindShell:
		want := c.Desired.Data.(*Data).Name
		if !m.binaryExists(want) {
			return fmt.Errorf("shell %s still does not exist after its dependencies applied", want)
		}
		if !m.readShells()[want] {
			return fmt.Errorf("shell %s is not listed in /etc/shells", want)
		}
	}
	return nil
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	results := map[resource.Address]resource.Result{}
	adds := map[string][]*resource.Change{}
	var users []string
	var other []*resource.Change
	for _, c := range cs {
		user, kind, _, _ := parseID(c.Addr.ID)
		switch {
		case c.Action == resource.Forget:
			results[c.Addr] = modules.Forgotten(c)
		case c.Action == resource.Adopt:
			results[c.Addr] = modules.OK(c, c.NewState)
		case kind == KindGroup:
			if _, ok := adds[user]; !ok {
				users = append(users, user)
			}
			adds[user] = append(adds[user], c)
		default:
			other = append(other, c)
		}
	}
	sudo := func(argv ...string) error {
		_, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true})
		return err
	}
	changed := map[string]bool{}
	for _, user := range users {
		var names []string
		for _, c := range adds[user] {
			_, _, name, _ := parseID(c.Addr.ID)
			names = append(names, name)
		}
		err := sudo("usermod", "-aG", strings.Join(names, ","), user)
		for _, c := range adds[user] {
			if err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
			origin := c.State.String("origin")
			if origin == "" {
				origin = "created"
			}
			results[c.Addr] = modules.OK(c, resource.Attrs{"origin": origin})
			changed[user] = true
		}
	}
	for _, c := range other {
		user, kind, name, _ := parseID(c.Addr.ID)
		switch kind {
		case KindRemoveGroup:
			if err := sudo("gpasswd", "-d", user, name); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
			results[c.Addr] = resource.Result{Addr: c.Addr}
			changed[user] = true
		case KindShell:
			cur := c.Live.Attrs.String("shell")
			if c.Action == resource.Delete {
				if err := sudo("usermod", "-s", c.State.String("previous"), user); err != nil {
					results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
					continue
				}
				results[c.Addr] = modules.Forgotten(c)
				continue
			}
			want := c.Desired.Data.(*Data).Name
			if err := sudo("usermod", "-s", want, user); err != nil {
				results[c.Addr] = resource.Result{Addr: c.Addr, Err: err}
				continue
			}
			results[c.Addr] = modules.OK(c, shellState(c.State, cur, want))
		default:
			results[c.Addr] = resource.Result{Addr: c.Addr, Err: fmt.Errorf("unsupported change %s", c.Action)}
		}
	}
	for _, user := range sortedKeys(changed) {
		rt.Notice("group membership changed for %s; log out and back in for it to take effect", user)
	}
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, results[c.Addr])
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
