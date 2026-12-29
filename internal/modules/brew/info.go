package brew

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	KindFormula = "formula"
	KindCask    = "cask"
)

// Pkg is an installed (or classified) formula or cask.
type Pkg struct {
	Name string
	// FullName is owner/tap/name for third-party taps, otherwise the name.
	FullName  string
	Kind      string
	Version   string
	Tap       string
	Pinned    bool
	OnRequest bool
	Aliases   []string
	// Hidden is a formula keg that brew does not load because its tap is untrusted.
	Hidden bool
}

type infoJSON struct {
	Formulae []struct {
		Name      string   `json:"name"`
		FullName  string   `json:"full_name"`
		Tap       string   `json:"tap"`
		Aliases   []string `json:"aliases"`
		Oldnames  []string `json:"oldnames"`
		Pinned    bool     `json:"pinned"`
		LinkedKeg string   `json:"linked_keg"`
		Installed []struct {
			Version            string `json:"version"`
			InstalledOnRequest bool   `json:"installed_on_request"`
		} `json:"installed"`
	} `json:"formulae"`
	Casks []struct {
		Token     string   `json:"token"`
		FullToken string   `json:"full_token"`
		Tap       string   `json:"tap"`
		OldTokens []string `json:"old_tokens"`
		Installed string   `json:"installed"`
	} `json:"casks"`
}

// ParseInfo reads "brew info --json=v2" output.
func ParseInfo(data []byte) ([]Pkg, error) {
	var raw infoJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse brew info: %w", err)
	}
	var out []Pkg
	for _, f := range raw.Formulae {
		p := Pkg{Name: f.Name, FullName: f.FullName, Kind: KindFormula, Tap: f.Tap, Pinned: f.Pinned}
		if p.FullName == "" {
			p.FullName = p.Name
		}
		p.Aliases = append(append(p.Aliases, f.Aliases...), f.Oldnames...)
		for _, in := range f.Installed {
			if in.InstalledOnRequest {
				p.OnRequest = true
			}
			if p.Version == "" || in.Version == f.LinkedKeg {
				p.Version = in.Version
			}
		}
		if f.LinkedKeg == "" && len(f.Installed) > 0 {
			p.Version = f.Installed[len(f.Installed)-1].Version
		}
		out = append(out, p)
	}
	for _, c := range raw.Casks {
		p := Pkg{Name: c.Token, FullName: c.FullToken, Kind: KindCask, Tap: c.Tap, Version: c.Installed, OnRequest: true, Aliases: c.OldTokens}
		if p.FullName == "" {
			p.FullName = p.Name
		}
		out = append(out, p)
	}
	return out, nil
}

// ParseLines returns the first field of every non-empty line.
func ParseLines(data []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) > 0 {
			out = append(out, f[0])
		}
	}
	return out
}

type snapshot struct {
	pkgs     []Pkg
	formulae map[string]int
	casks    map[string]int
	taps     map[string]bool
	// trust is nil for a brew without "brew trust", which loads every tap.
	trust *trust
	// racks are installed formula names, including those brew info leaves out.
	racks map[string]bool
}

// trust is what Homebrew may load from third-party taps: whole taps, or single formulae and casks.
type trust struct {
	taps  map[string]bool
	items map[string]bool
}

// ParseTrust reads "brew trust --json=v1" output.
func ParseTrust(data []byte) (*trust, error) {
	var raw struct {
		Taps     []string `json:"taps"`
		Formulae []string `json:"formulae"`
		Casks    []string `json:"casks"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse brew trust: %w", err)
	}
	t := &trust{taps: map[string]bool{}, items: map[string]bool{}}
	for _, n := range raw.Taps {
		t.taps[strings.ToLower(n)] = true
	}
	for _, n := range append(raw.Formulae, raw.Casks...) {
		t.items[strings.ToLower(n)] = true
	}
	return t, nil
}

// loads reports whether Homebrew loads a tap-qualified name without a trust prompt.
func (s *snapshot) loads(name string) bool {
	t := tapOf(name)
	return s == nil || s.trust == nil || t == "" || s.trust.taps[t] || s.trust.items[strings.ToLower(name)]
}

func newSnapshot(pkgs []Pkg, taps []string) *snapshot {
	s := &snapshot{pkgs: pkgs, formulae: map[string]int{}, casks: map[string]int{}, taps: map[string]bool{}}
	for i, p := range pkgs {
		idx := s.formulae
		if p.Kind == KindCask {
			idx = s.casks
		}
		for _, k := range append([]string{p.FullName, p.Name}, p.Aliases...) {
			if _, ok := idx[norm(k)]; !ok && k != "" {
				idx[norm(k)] = i
			}
		}
	}
	for _, t := range taps {
		s.taps[strings.ToLower(t)] = true
	}
	return s
}

// norm lowercases a name and drops the implicit official tap prefixes.
func norm(name string) string {
	n := strings.ToLower(name)
	for _, p := range []string{"homebrew/core/", "homebrew/cask/"} {
		n = strings.TrimPrefix(n, p)
	}
	return n
}

// lookup finds a package by name; an empty kind prefers a formula.
func (s *snapshot) lookup(name, kind string) (Pkg, bool) {
	if s == nil {
		return Pkg{}, false
	}
	n := norm(name)
	if kind != KindCask {
		if i, ok := s.formulae[n]; ok {
			return s.pkgs[i], true
		}
	}
	if kind != KindFormula {
		if i, ok := s.casks[n]; ok {
			return s.pkgs[i], true
		}
	}
	return Pkg{}, false
}

// hidden finds a keg of a tap-qualified formula whose tap brew does not load yet.
// brew info --installed leaves such kegs out, so they show only as racks.
func (s *snapshot) hidden(name string) (Pkg, bool) {
	if s == nil || tapOf(name) == "" || s.loads(name) || !s.racks[strings.ToLower(shortName(name))] {
		return Pkg{}, false
	}
	if _, ok := s.formulae[strings.ToLower(shortName(name))]; ok {
		return Pkg{}, false
	}
	return Pkg{Name: shortName(name), FullName: name, Kind: KindFormula, Tap: tapOf(name), OnRequest: true, Hidden: true}, true
}

func (s *snapshot) tapUsers(tap string) []Pkg {
	if s == nil {
		return nil
	}
	var out []Pkg
	for _, p := range s.pkgs {
		if strings.EqualFold(p.Tap, tap) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FullName < out[j].FullName })
	return out
}

// tapOf returns the tap of an owner/tap/name item, or "" for plain and official names.
func tapOf(name string) string {
	parts := strings.Split(name, "/")
	if len(parts) != 3 {
		return ""
	}
	t := strings.ToLower(parts[0] + "/" + parts[1])
	if t == "homebrew/core" || t == "homebrew/cask" {
		return ""
	}
	return t
}

func shortName(name string) string {
	return name[strings.LastIndex(name, "/")+1:]
}
