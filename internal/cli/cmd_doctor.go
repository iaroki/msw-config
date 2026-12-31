package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/facts"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
)

type doctorReport struct {
	w     io.Writer
	fails int
}

func (d *doctorReport) line(level, format string, args ...any) {
	fmt.Fprintf(d.w, "%-4s  %s\n", level, fmt.Sprintf(format, args...))
}

func (d *doctorReport) ok(format string, args ...any)   { d.line("ok", format, args...) }
func (d *doctorReport) warn(format string, args ...any) { d.line("warn", format, args...) }
func (d *doctorReport) fail(format string, args ...any) {
	d.fails++
	d.line("fail", format, args...)
}

func doctorNoEnv(string) string { return "" }

func newDoctorCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check facts, binaries, privileges, keys, state and config for the current spec",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(g, cmd)
		},
	}
}

func factsSummary(f facts.Facts) string {
	parts := []string{strings.TrimSpace(strings.Join([]string{f.OS, f.Distro, f.Version}, " "))}
	if f.Codename != "" {
		parts[0] += " (" + f.Codename + ")"
	}
	parts = append(parts, f.Arch, "host "+f.Hostname, "user "+f.User)
	if f.Desktop != "" {
		parts = append(parts, "desktop "+f.Desktop)
	}
	if f.Systemd {
		parts = append(parts, "systemd")
	}
	if f.WSL {
		parts = append(parts, "wsl")
	}
	if len(f.Managers) > 0 {
		parts = append(parts, "managers "+strings.Join(f.Managers, ","))
	}
	return strings.Join(parts, ", ")
}

func runDoctor(g *globals, cmd *cobra.Command) error {
	ctx := cmd.Context()
	d := &doctorReport{w: cmd.OutOrStdout()}
	f := g.facts(cmd)
	d.ok("facts: %s", factsSummary(f))
	if f.Root {
		d.warn("running as root: msw expects your user and asks for sudo when needed")
	}

	var s *app.Session
	if ref, err := app.SpecRef(g.f, f.Hostname); err != nil {
		d.warn("spec: %v", err)
	} else if s, err = g.open(cmd, false); err != nil {
		d.fail("spec %s: %v", ref, err)
	} else {
		defer s.Close()
		d.ok("spec: %s (%d file(s))", s.SpecLoc.Display, len(s.Spec.Loaded))
		for _, i := range s.Issues {
			if i.Level == spec.Error {
				d.fail("spec: %s", i.String())
			}
		}
	}

	var r *config.Resolved
	if s != nil {
		r = s.Config
	} else if ur, err := app.UserConfig(g.f); err == nil {
		r = ur
	} else {
		r, _ = config.Resolve(nil, doctorNoEnv, nil, nil)
	}
	c := r.Config

	uses := func(path ...string) bool {
		if s == nil {
			return false
		}
		n := s.Spec.Tree.Lookup(path...)
		return n != nil && !n.IsNull() && (n.IsScalar() || len(n.Entries) > 0 || len(n.Items) > 0)
	}
	need := map[string]string{}
	if uses("packages", "system") || uses("repos", "apt") || uses("repos", "dnf") || uses("repos", "release") || uses("repos", "copr") {
		switch f.SystemPM {
		case "apt":
			need["apt-get"] = "packages.system"
		case "dnf", "dnf5":
			need[f.SystemPM] = "packages.system"
		}
	}
	if !f.Root && (uses("packages", "system") || uses("repos") || uses("files", "system") || uses("services") || uses("system") || uses("users")) {
		need[c.Privilege.Method] = "system changes"
	}
	if uses("dconf") {
		need["dconf"] = "dconf"
	}
	if uses("services") {
		need["systemctl"] = "services"
	}
	want := map[string]string{"sops": "msw secret commands", "git": "git:: sources"}
	if uses("git") {
		need["git"] = "git"
	}
	if s != nil {
		for _, name := range slices.Sorted(maps.Keys(s.Spec.Secrets)) {
			if sec := s.Spec.Secrets[name]; sec.IsRef() {
				need[sec.Backend()] = "secrets." + name
			}
		}
	}
	if uses("downloads") {
		want["tar"] = "downloads: .tar.xz and .tar.zst assets"
		want["xz"] = "downloads: .tar.xz assets"
		want["zstd"] = "downloads: .tar.zst assets"
	}
	if uses("packages", "brew") {
		want["brew"] = "packages.brew (msw bootstrap installs it)"
	}
	if uses("packages", "flatpak") {
		want["flatpak"] = "packages.flatpak (installed as a system package)"
	}

	names := []string{c.Privilege.Method, "apt-get", "dnf", "brew", "flatpak", "dconf", "systemctl", "sops", "git", "pass", "passage", "tar", "xz", "zstd"}
	if f.SystemPM == "dnf5" {
		names = append(names, "dnf5")
	}
	for _, name := range names {
		b, err := c.ResolveBinary(name, os.Getenv)
		switch {
		case err == nil:
			d.ok("%s: %s (%s)", name, b.Path, b.Origin)
		case need[name] != "":
			d.fail("%s: %v (needed for %s)", name, err, need[name])
		case want[name] != "":
			d.warn("%s: %v (used by %s)", name, err, want[name])
		default:
			d.ok("%s: not installed (not used by this spec)", name)
		}
	}

	if !f.Root && s != nil {
		m := c.Privilege.Method
		if _, err := s.Runtime.Run.Run(ctx, runner.Cmd{Argv: []string{m, "-n", "true"}}); err == nil {
			d.ok("%s -n true: works without a password", m)
		} else {
			d.warn("%s -n true: needs a password; msw asks for it interactively, auto mode fails on privileged changes", m)
		}
	}

	if f.OS == "linux" {
		switch {
		case f.SessionBus != "":
			d.ok("session bus: %s", f.SessionBus)
		case uses("dconf"):
			d.fail("session bus: none (DBUS_SESSION_BUS_ADDRESS unset); dconf needs one, run inside the desktop session or dbus-run-session")
		default:
			d.warn("session bus: none (only dconf needs it)")
		}
	}

	keys := findAgeKeys(c.Secrets.SopsAgeKeyFile)
	needKey := false
	if s != nil {
		for _, lf := range s.Spec.Loaded {
			if lf.Sops {
				needKey = true
			}
		}
		if c.State.Encrypt {
			needKey = true
		}
	}
	switch {
	case len(keys.Recipients) > 0:
		d.ok("age key: %s (%d recipient(s))", keys.Source, len(keys.Recipients))
	case needKey:
		d.fail("age key: none found (SOPS_AGE_KEY_FILE, SOPS_AGE_KEY, secrets.sops_age_key_file, %s); this spec needs one", sopsAgeKeyFile())
	default:
		d.warn("age key: none found (only SOPS secrets and encrypted state need one)")
	}

	if s != nil {
		p := s.StatePath()
		if data, err := os.ReadFile(p); err == nil {
			enc := state.IsEncrypted(data)
			_, _, serial, _ := state.Header(data)
			mode := "plaintext"
			if enc {
				mode = "encrypted"
			}
			d.ok("state: %s (%s, serial %d)", p, mode, serial)
			if enc != c.State.Encrypt {
				d.warn("state: state.encrypt is %v (%s) but the file is %s; the next apply converts it", c.State.Encrypt, r.Origins["state.encrypt"], mode)
			}
			if enc && len(keys.Recipients) == 0 {
				d.fail("state: encrypted, but no age key was found to decrypt it")
			}
		} else if errors.Is(err, os.ErrNotExist) {
			d.ok("state: %s (not created yet)", p)
		} else {
			d.fail("state: %v", err)
		}
		d.ok("lock: %s", state.LockPath(p))
	}

	up := config.UserConfigPath(g.f.Config, os.Getenv)
	switch src, err := config.LoadFile(up, config.ScopeUser); {
	case err != nil:
		d.fail("user config: %v", err)
	case src == nil:
		d.ok("user config: %s (missing; defaults apply)", up)
	default:
		if _, err := config.Resolve([]config.Source{*src}, doctorNoEnv, nil, nil); err != nil {
			d.fail("user config: %v", err)
		} else {
			d.ok("user config: %s", up)
		}
	}
	rp := config.FindRepoConfig(repoStartDir(g))
	if s != nil {
		rp = s.RepoConfig
	}
	if rp == "" {
		d.ok("repo config: none (no msw.yaml)")
	} else if src, err := app.LoadRepoConfig(g.f, rp); err != nil {
		d.fail("repo config: %v", err)
	} else if src == nil {
		d.ok("repo config: none (%s is empty)", rp)
	} else if _, err := config.Resolve([]config.Source{*src}, doctorNoEnv, nil, nil); err != nil {
		d.fail("repo config: %v", err)
	} else {
		d.ok("repo config: %s", rp)
	}
	if err := c.CheckBinaries(os.Getenv); err != nil {
		d.fail("binaries: %v", err)
	}

	fmt.Fprintln(d.w, "\nconfig show --origin:")
	if _, err := d.w.Write(yamlout.Marshal(configTree(r, true))); err != nil {
		return err
	}
	if d.fails > 0 {
		return &ExitError{Code: 1, Err: fmt.Errorf("doctor: %d check(s) failed", d.fails)}
	}
	return nil
}
