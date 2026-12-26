package brew

import (
	"context"
	"sort"
	"strings"

	"msw/internal/modules"
	"msw/internal/ytree"
)

var builtinTaps = map[string]bool{"homebrew/core": true, "homebrew/cask": true}

// Import returns a spec fragment with what the user installed: top-level formulae installed on request
// (not dependencies of other formulae), casks, pins and third-party taps.
func (m *Mod) Import(ctx context.Context, rt *modules.Runtime) (*ytree.Node, error) {
	if _, ok := m.Locate(rt); !ok {
		return nil, nil
	}
	snap, err := m.observe(ctx, rt)
	if err != nil {
		return nil, err
	}
	out, err := m.brew(ctx, rt, false, "leaves", "--installed-on-request")
	if err != nil {
		return nil, err
	}
	leaves := map[string]bool{}
	for _, l := range ParseLines(out) {
		leaves[strings.ToLower(l)] = true
	}
	sort.Slice(snap.pkgs, func(i, j int) bool { return snap.pkgs[i].FullName < snap.pkgs[j].FullName })
	install := ytree.NewSeq()
	for _, p := range snap.pkgs {
		if p.Kind == KindFormula && !leaves[strings.ToLower(p.FullName)] && !leaves[strings.ToLower(p.Name)] {
			continue
		}
		name := p.FullName
		if t := strings.ToLower(p.Tap); builtinTaps[t] || t == "" {
			name = p.Name
		}
		if !p.Pinned {
			install.Items = append(install.Items, ytree.NewString(name))
			continue
		}
		item := ytree.NewMap()
		item.Set("name", ytree.NewString(name))
		item.Set("hold", ytree.NewBool(true))
		install.Items = append(install.Items, item)
	}
	var taps []string
	for t := range snap.taps {
		if !builtinTaps[t] {
			taps = append(taps, t)
		}
	}
	sort.Strings(taps)
	sec := ytree.NewMap()
	if len(taps) > 0 {
		sec.Set("taps", ytree.NewStrings(taps...))
	}
	sec.Set("install", install)
	pk := ytree.NewMap()
	pk.Set("brew", sec)
	frag := ytree.NewMap()
	frag.Set("packages", pk)
	return frag, nil
}
