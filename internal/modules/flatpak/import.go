package flatpak

import (
	"context"
	"sort"
	"strings"

	"msw/internal/modules"
	"msw/internal/ytree"
)

// Import returns a spec fragment with the apps of the installation most apps live in; apps from other
// remotes need that remote's url added by hand. A spec has one scope, so apps of the other installation
// are only named in a comment.
func (m *Mod) Import(ctx context.Context, rt *modules.Runtime) (*ytree.Node, error) {
	if !m.installed(rt) {
		return nil, nil
	}
	if err := m.observe(ctx, rt); err != nil {
		return nil, err
	}
	apps := append([]App(nil), m.apps...)
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	counts := map[string]int{}
	for _, a := range apps {
		counts[a.Installation]++
	}
	scope := ScopeSystem
	if counts[ScopeUser] > counts[ScopeSystem] {
		scope = ScopeUser
	}
	install := ytree.NewSeq()
	seen := map[string]bool{}
	var other []string
	for _, a := range apps {
		if a.Installation != scope {
			other = append(other, a.ID+" ("+a.Installation+")")
			continue
		}
		if seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		if a.Origin == Flathub && !a.Masked {
			install.Items = append(install.Items, ytree.NewString(a.ID))
			continue
		}
		item := ytree.NewMap()
		item.Set("name", ytree.NewString(a.ID))
		if a.Origin != Flathub && a.Origin != "" {
			item.Set("remote", ytree.NewString(a.Origin))
		}
		if a.Masked {
			item.Set("hold", ytree.NewBool(true))
		}
		install.Items = append(install.Items, item)
	}
	if len(other) > 0 {
		install.HeadComment = []string{"Not imported, installed in another installation: " + strings.Join(other, ", ")}
	}
	sec := ytree.NewMap()
	sec.Set("init", ytree.NewBool(true))
	if scope == ScopeUser {
		sec.Set("scope", ytree.NewString(ScopeUser))
	}
	sec.Set("install", install)
	pk := ytree.NewMap()
	pk.Set("flatpak", sec)
	frag := ytree.NewMap()
	frag.Set("packages", pk)
	return frag, nil
}
