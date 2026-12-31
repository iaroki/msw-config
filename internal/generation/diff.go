package generation

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pmezard/go-difflib/difflib"

	"msw/internal/resource"
	"msw/internal/secrets"
	"msw/internal/state"
)

func flat(st *state.State) map[string]resource.Attrs {
	out := map[string]resource.Attrs{}
	if st == nil {
		return out
	}
	for _, a := range st.Addresses() {
		attrs, _ := st.Get(a)
		out[a.String()] = attrs
	}
	return out
}

func short(v any) string {
	s := fmt.Sprint(v)
	if len(s) > 60 {
		s = s[:57] + "..."
	}
	return s
}

// DiffResources lists resources added, removed and changed from a to b, one per line.
func DiffResources(a, b *state.State) []string {
	fa, fb := flat(a), flat(b)
	keys := slices.Sorted(maps.Keys(fa))
	for k := range fb {
		if _, ok := fa[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		x, inA := fa[k]
		y, inB := fb[k]
		switch {
		case !inA:
			out = append(out, "+ "+k)
		case !inB:
			out = append(out, "- "+k)
		default:
			names := slices.Sorted(maps.Keys(x))
			for n := range y {
				if _, ok := x[n]; !ok {
					names = append(names, n)
				}
			}
			slices.Sort(names)
			var diffs []string
			for _, n := range slices.Compact(names) {
				if fmt.Sprint(x[n]) == fmt.Sprint(y[n]) || n == "ran" {
					continue
				}
				switch {
				case strings.Contains(n, "hmac"):
					diffs = append(diffs, n+" changed")
				default:
					diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", n, show(x, n), show(y, n)))
				}
			}
			if len(diffs) > 0 {
				out = append(out, "~ "+k+": "+strings.Join(diffs, ", "))
			}
		}
	}
	return out
}

func show(a resource.Attrs, n string) string {
	v, ok := a[n]
	if !ok {
		return "(none)"
	}
	return short(v)
}

// DiffInputs returns unified diffs of the input files from a to b; SOPS files are named, not shown.
func DiffInputs(s *Store, a, b *Manifest) (string, error) {
	ia, ib := map[string]Input{}, map[string]Input{}
	for _, in := range a.Inputs {
		ia[in.Path] = in
	}
	for _, in := range b.Inputs {
		ib[in.Path] = in
	}
	paths := slices.Sorted(maps.Keys(ia))
	for p := range ib {
		if _, ok := ia[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	var out strings.Builder
	read := func(in Input, ok bool) ([]byte, error) {
		if !ok {
			return nil, nil
		}
		return s.Object(in.Blob)
	}
	for _, p := range paths {
		x, okA := ia[p]
		y, okB := ib[p]
		if okA && okB && x.Blob == y.Blob {
			if x.Mode != y.Mode {
				fmt.Fprintf(&out, "mode %s: %s -> %s\n", p, x.Mode, y.Mode)
			}
			continue
		}
		old, err := read(x, okA)
		if err != nil {
			return "", err
		}
		cur, err := read(y, okB)
		if err != nil {
			return "", err
		}
		if secrets.IsSopsFile(p, old) || secrets.IsSopsFile(p, cur) {
			fmt.Fprintf(&out, "SOPS file %s changed\n", p)
			continue
		}
		from, to := "a/"+p, "b/"+p
		if !okA {
			from = "/dev/null"
		}
		if !okB {
			to = "/dev/null"
		}
		d, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: difflib.SplitLines(string(old)), B: difflib.SplitLines(string(cur)), FromFile: from, ToFile: to, Context: 3})
		if err != nil {
			return "", err
		}
		out.WriteString(d)
	}
	return out.String(), nil
}
