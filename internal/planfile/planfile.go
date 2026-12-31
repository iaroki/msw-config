// Package planfile saves a plan and checks it for staleness before apply.
package planfile

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"msw/internal/engine"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

type Change struct {
	Address string `json:"address"`
	Action  string `json:"action"`
	Label   string `json:"label,omitempty"`
}

// File is a saved plan: its changes, what they were planned against, and the run options apply replays.
type File struct {
	Kind     string           `json:"kind"`
	Version  int              `json:"version"`
	Created  string           `json:"created"`
	Spec     string           `json:"spec"`
	SpecHash string           `json:"spec_hash"`
	Source   *spec.RemoteInfo `json:"source,omitempty"`
	// State is the absolute path of the state file.
	State   string   `json:"state,omitempty"`
	Lineage string   `json:"lineage,omitempty"`
	Serial  int      `json:"serial"`
	Targets []string `json:"targets,omitempty"`
	Skips   []string `json:"skips,omitempty"`
	// Vars names the --var flags. Values may be secret, so they are not stored; the spec hash covers them.
	Vars          []string `json:"vars,omitempty"`
	NoDeps        bool     `json:"no_deps,omitempty"`
	SkipSensitive bool     `json:"skip_sensitive,omitempty"`
	// Generation is the generation the plan restores; 0 for a plan of the current spec.
	Generation int      `json:"generation,omitempty"`
	Changes    []Change `json:"changes"`
}

// FromPlan records the pending changes of p and the state they were planned against.
// in carries the spec, its hash and the run options.
func FromPlan(p *engine.Plan, st *state.State, in File) *File {
	f := in
	f.Kind, f.Version, f.Created = spec.KindPlan, 1, time.Now().UTC().Format(time.RFC3339)
	f.Lineage, f.Serial = "", st.Serial
	if st.Exists() {
		f.Lineage = st.Lineage
	}
	f.Changes = []Change{}
	for _, c := range p.Pending() {
		f.Changes = append(f.Changes, Change{Address: c.Addr.String(), Action: string(c.Action), Label: c.Label})
	}
	return &f
}

// VarNames returns the sorted names of --var k=v flags.
func VarNames(vars []string) []string {
	var out []string
	for _, v := range vars {
		k, _, _ := strings.Cut(v, "=")
		out = append(out, k)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// CheckVars requires the --var flags the plan was made with, since their values are not stored.
func (f *File) CheckVars(vars []string) error {
	if slices.Equal(VarNames(vars), f.Vars) {
		return nil
	}
	if len(f.Vars) == 0 {
		return errors.New("the saved plan was made without --var; drop it")
	}
	return fmt.Errorf("the saved plan was made with --var for %s; pass the same --var flags (values are not saved)", strings.Join(f.Vars, ", "))
}

func (f *File) Marshal() []byte { return yamlout.Marshal(ytree.FromValue(f)) }

func Parse(path string, data []byte) (*File, error) {
	t, err := ytree.Parse(path, data)
	if err != nil {
		return nil, err
	}
	if k := t.Get("kind"); k == nil || k.Value != spec.KindPlan {
		return nil, fmt.Errorf("%s is not a saved plan (kind: \"plan\")", path)
	}
	var f File
	if err := ytree.Decode(t, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Version > 1 {
		return nil, fmt.Errorf("%s was written by a newer msw (plan version %d)", path, f.Version)
	}
	return &f, nil
}

// Check compares the saved plan with a fresh plan and state.
func (f *File) Check(p *engine.Plan, specHash string, src *spec.RemoteInfo, st *state.State) error {
	var why []string
	if f.SpecHash != specHash {
		why = append(why, "the spec changed")
	}
	if f.Source != nil && (src == nil || src.Commit != f.Source.Commit) {
		why = append(why, "the source commit changed")
	}
	switch {
	case f.Lineage != "" && f.Lineage != st.Lineage:
		why = append(why, "the state belongs to another lineage")
	case f.Serial != st.Serial:
		why = append(why, fmt.Sprintf("the state moved (serial %d, now %d)", f.Serial, st.Serial))
	}
	want := map[string]string{}
	for _, c := range f.Changes {
		want[c.Address] = c.Action
	}
	got := map[string]string{}
	for _, c := range p.Pending() {
		got[c.Addr.String()] = string(c.Action)
	}
	var diff []string
	for a, act := range want {
		if got[a] != act {
			diff = append(diff, a)
		}
	}
	for a := range got {
		if _, ok := want[a]; !ok {
			diff = append(diff, a)
		}
	}
	if len(diff) > 0 {
		sort.Strings(diff)
		if len(diff) > 5 {
			diff = append(diff[:5], "...")
		}
		why = append(why, "the system changed: "+strings.Join(diff, ", "))
	}
	if len(why) > 0 {
		return fmt.Errorf("saved plan is stale: %s; run msw plan again", strings.Join(why, "; "))
	}
	return nil
}

// Only returns the addresses the saved plan approved.
func (f *File) Only() map[resource.Address]bool {
	out := map[resource.Address]bool{}
	for _, c := range f.Changes {
		if a, err := resource.ParseAddress(c.Address); err == nil {
			out[a] = true
		}
	}
	return out
}
