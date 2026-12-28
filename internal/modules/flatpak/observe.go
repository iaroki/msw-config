package flatpak

import (
	"bufio"
	"bytes"
	"strings"
)

// App is one installed application ref.
type App struct {
	ID           string
	Installation string
	Origin       string
	Branch       string
	Commit       string
	Masked       bool
}

// Remote is one configured remote.
type Remote struct {
	Name     string
	Scope    string
	Disabled bool
}

func lines(out []byte) []string {
	var res []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if l := strings.TrimRight(sc.Text(), "\r"); strings.TrimSpace(l) != "" {
			res = append(res, l)
		}
	}
	return res
}

// ParseList reads "flatpak list --app --columns=application,installation,origin,branch,active".
func ParseList(out []byte) []App {
	var apps []App
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		if len(f) < 4 || f[0] == "Application ID" {
			continue
		}
		a := App{ID: strings.TrimSpace(f[0]), Installation: strings.TrimSpace(f[1]), Origin: strings.TrimSpace(f[2]), Branch: strings.TrimSpace(f[3])}
		if len(f) > 4 {
			a.Commit = strings.TrimSpace(f[4])
		}
		apps = append(apps, a)
	}
	return apps
}

// ParseRemotes reads "flatpak remotes --show-disabled --columns=name,options".
func ParseRemotes(out []byte) []Remote {
	var rs []Remote
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		if f[0] == "Name" {
			continue
		}
		r := Remote{Name: strings.TrimSpace(f[0]), Scope: ScopeSystem}
		if len(f) > 1 {
			for _, o := range strings.Split(f[1], ",") {
				switch o = strings.TrimSpace(o); o {
				case "disabled":
					r.Disabled = true
				case ScopeUser, ScopeSystem:
					r.Scope = o
				}
			}
		}
		rs = append(rs, r)
	}
	return rs
}

// ParseMasks reads the pattern list printed by "flatpak mask" without arguments.
func ParseMasks(out []byte) []string {
	var ps []string
	for _, l := range lines(out) {
		l = strings.TrimSpace(l)
		if strings.HasSuffix(l, ":") || strings.HasPrefix(l, "No masked") {
			continue
		}
		ps = append(ps, l)
	}
	return ps
}

// sameCommit compares commits, allowing either side to be abbreviated.
func sameCommit(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	n := min(len(a), len(b))
	return strings.EqualFold(a[:n], b[:n])
}
