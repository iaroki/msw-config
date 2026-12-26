// Package state reads and writes <spec>.state.yaml: what msw manages and its last-known attributes.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

const SupportedVersion = 1

type Host struct {
	Hostname string `json:"hostname"`
	Machine  string `json:"machine"`
	OS       string `json:"os"`
	Distro   string `json:"distro,omitempty"`
}

type State struct {
	Version   int
	Lineage   string
	Serial    int
	Spec      string
	Source    *spec.RemoteInfo
	Host      Host
	LastApply string
	Resources map[string]map[string]resource.Attrs

	loadedHash string
	exists     bool
}

// New returns an empty state with a fresh lineage.
func New(specName string) *State {
	return &State{Version: SupportedVersion, Lineage: uuid.NewString(), Spec: specName, Resources: map[string]map[string]resource.Attrs{}}
}

func (s *State) Exists() bool { return s.exists }

func (s *State) Get(a resource.Address) (resource.Attrs, bool) {
	m := s.Resources[a.Module]
	if m == nil {
		return nil, false
	}
	v, ok := m[a.ID]
	return v, ok
}

func (s *State) Set(a resource.Address, attrs resource.Attrs) {
	if attrs == nil {
		attrs = resource.Attrs{}
	}
	if s.Resources == nil {
		s.Resources = map[string]map[string]resource.Attrs{}
	}
	m := s.Resources[a.Module]
	if m == nil {
		m = map[string]resource.Attrs{}
		s.Resources[a.Module] = m
	}
	m[a.ID] = attrs
}

func (s *State) Delete(a resource.Address) {
	if m := s.Resources[a.Module]; m != nil {
		delete(m, a.ID)
		if len(m) == 0 {
			delete(s.Resources, a.Module)
		}
	}
}

// Addresses lists every resource in state, sorted.
func (s *State) Addresses() []resource.Address {
	var out []resource.Address
	for m, ids := range s.Resources {
		for id := range ids {
			out = append(out, resource.Addr(m, id))
		}
	}
	resource.SortAddresses(out)
	return out
}

// Changed reports whether resources differ from what was loaded.
func (s *State) Changed() bool { return s.resourcesHash() != s.loadedHash }

func (s *State) resourcesHash() string {
	n := ytree.FromValue(s.Resources)
	n.SortKeys()
	sum := sha256.Sum256(yamlout.Marshal(n))
	return hex.EncodeToString(sum[:])
}

// Tree renders the state for writing; keys are sorted for stable diffs.
func (s *State) Tree() *ytree.Node {
	root := ytree.NewMap()
	kind := ytree.NewString(spec.KindState)
	kind.HeadComment = []string{`Managed by msw. Change it with "msw state ...", not by hand.`}
	root.Set("kind", kind)
	root.Set("version", ytree.NewInt(int64(s.Version)))
	root.Set("lineage", ytree.NewString(s.Lineage))
	root.Set("serial", ytree.NewInt(int64(s.Serial)))
	root.Set("spec", ytree.NewString(s.Spec))
	if s.Source != nil {
		root.Set("source", ytree.FromValue(s.Source))
	}
	root.Set("host", ytree.FromValue(s.Host))
	if s.LastApply != "" {
		root.Set("last_apply", ytree.NewString(s.LastApply))
	}
	res := ytree.FromValue(s.Resources)
	res.SortKeys()
	// Small attribute maps such as previous: { enabled: false } read better inline.
	res.Walk(func(p []string, n *ytree.Node) bool {
		if len(p) == 3 && n.IsMap() && len(n.Entries) <= 3 && scalarsOnly(n) {
			n.Flow = true
		}
		return true
	})
	root.Set("resources", res)
	return root
}

func scalarsOnly(n *ytree.Node) bool {
	for _, e := range n.Entries {
		if !e.Value.IsScalar() && !e.Value.IsNull() {
			return false
		}
	}
	return true
}

func (s *State) Marshal() []byte { return yamlout.Marshal(s.Tree()) }

// Parse reads a plaintext state document.
func Parse(name string, data []byte) (*State, error) {
	t, err := ytree.Parse(name, data)
	if err != nil {
		return nil, err
	}
	if k := t.Get("kind"); k == nil || k.Value != spec.KindState {
		got := "none"
		if k != nil {
			got = k.Value
		}
		return nil, fmt.Errorf("%s: not a state file (kind: %s)", name, got)
	}
	if err := migrate(t); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	s := &State{Version: SupportedVersion, Resources: map[string]map[string]resource.Attrs{}, exists: true}
	s.Lineage = scalar(t, "lineage")
	s.Serial, _ = strconv.Atoi(scalar(t, "serial"))
	s.Spec = scalar(t, "spec")
	s.LastApply = scalar(t, "last_apply")
	if h := t.Get("host"); h.IsMap() {
		s.Host = Host{Hostname: scalar(h, "hostname"), Machine: scalar(h, "machine"), OS: scalar(h, "os"), Distro: scalar(h, "distro")}
	}
	if src := t.Get("source"); src.IsMap() {
		s.Source = &spec.RemoteInfo{URL: scalar(src, "url"), Ref: scalar(src, "ref"), Commit: scalar(src, "commit")}
	}
	if r := t.Get("resources"); r.IsMap() {
		for _, m := range r.Entries {
			ids := map[string]resource.Attrs{}
			for _, e := range m.Value.Entries {
				attrs := resource.Attrs{}
				for _, a := range e.Value.Entries {
					attrs[a.Key] = a.Value.Plain()
				}
				ids[e.Key] = attrs
			}
			s.Resources[m.Key] = ids
		}
	}
	s.loadedHash = s.resourcesHash()
	return s, nil
}

func scalar(n *ytree.Node, k string) string {
	if v := n.Get(k); v != nil && v.IsScalar() {
		return v.Value
	}
	return ""
}

// markSaved records the current resources as persisted.
func (s *State) markSaved() {
	s.loadedHash = s.resourcesHash()
	s.exists = true
}

// CheckHost refuses a state that belongs to another machine.
func (s *State) CheckHost(machine, hostname string) error {
	if s.Host.Machine == "" || machine == "" || s.Host.Machine == machine {
		return nil
	}
	return fmt.Errorf("state belongs to another machine (hostname %q); a state file tracks one machine.\nhint: create a per-host spec (%s.yaml) that includes the shared layers", s.Host.Hostname, hostname)
}

// Filter returns addresses matching a predicate, sorted.
func (s *State) Filter(match func(resource.Address) bool) []resource.Address {
	var out []resource.Address
	for _, a := range s.Addresses() {
		if match(a) {
			out = append(out, a)
		}
	}
	return out
}

// PathFor maps a spec path to its state path: debian.yaml and debian.sops.yaml both give debian.state.yaml.
func PathFor(specPath string) string {
	p := specPath
	for _, suf := range []string{".yaml", ".yml"} {
		p = strings.TrimSuffix(p, suf)
	}
	p = strings.TrimSuffix(p, ".sops")
	return p + ".state.yaml"
}
