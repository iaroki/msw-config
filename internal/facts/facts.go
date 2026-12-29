// Package facts detects the machine msw runs on.
package facts

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Facts struct {
	OS         string   `json:"os"`
	Distro     string   `json:"distro"`
	IDLike     []string `json:"id_like,omitempty"`
	Codename   string   `json:"codename,omitempty"`
	Version    string   `json:"version,omitempty"`
	Arch       string   `json:"arch"`
	Desktop    string   `json:"desktop,omitempty"`
	WSL        bool     `json:"wsl"`
	Hostname   string   `json:"hostname"`
	User       string   `json:"user"`
	UID        int      `json:"uid"`
	Home       string   `json:"home"`
	Managers   []string `json:"package_managers,omitempty"`
	SystemPM   string   `json:"system_package_manager,omitempty"`
	BrewPrefix string   `json:"brew_prefix,omitempty"`
	SessionBus string   `json:"session_bus,omitempty"`
	MachineID  string   `json:"machine_id"`
	Systemd    bool     `json:"systemd"`
	Root       bool     `json:"root"`
	// Spec is set by the spec loader, not detected.
	Spec string `json:"spec,omitempty"`
}

// Detect gathers facts. lookPath and readFile are taken from the OS.
func Detect(ctx context.Context) Facts {
	d := detector{readFile: os.ReadFile, lookPath: exec.LookPath, env: os.Getenv, run: runCmd}
	return d.detect(ctx)
}

type detector struct {
	readFile func(string) ([]byte, error)
	lookPath func(string) (string, error)
	env      func(string) string
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func (d detector) detect(ctx context.Context) Facts {
	f := Facts{OS: runtime.GOOS, Arch: runtime.GOARCH}
	f.Hostname, _ = os.Hostname()
	if i := strings.IndexByte(f.Hostname, '.'); i > 0 && runtime.GOOS == "darwin" {
		f.Hostname = f.Hostname[:i]
	}
	if u, err := user.Current(); err == nil {
		f.User = u.Username
		f.Home = u.HomeDir
		f.UID, _ = strconv.Atoi(u.Uid)
	}
	if h := d.env("HOME"); h != "" {
		f.Home = h
	}
	f.Root = os.Geteuid() == 0
	switch runtime.GOOS {
	case "linux":
		d.linux(&f)
	case "darwin":
		d.darwin(ctx, &f)
	}
	for _, m := range []string{"apt-get", "dnf5", "dnf", "brew", "flatpak"} {
		if _, err := d.lookPath(m); err == nil {
			f.Managers = append(f.Managers, strings.TrimSuffix(m, "-get"))
		}
	}
	f.BrewPrefix = d.brewPrefix()
	if f.BrewPrefix != "" && !slices.Contains(f.Managers, "brew") {
		f.Managers = append(f.Managers, "brew")
	}
	return f
}

func (d detector) linux(f *Facts) {
	if data, err := d.readFile("/etc/os-release"); err == nil {
		osr := ParseOSRelease(data)
		f.Distro = osr["ID"]
		f.IDLike = strings.Fields(osr["ID_LIKE"])
		f.Codename = osr["VERSION_CODENAME"]
		f.Version = osr["VERSION_ID"]
	}
	if data, err := d.readFile("/proc/version"); err == nil {
		low := strings.ToLower(string(data))
		f.WSL = strings.Contains(low, "microsoft") || strings.Contains(low, "wsl")
	}
	f.Desktop = desktopName(d.env("XDG_CURRENT_DESKTOP"), d.env("DESKTOP_SESSION"))
	f.SessionBus = d.env("DBUS_SESSION_BUS_ADDRESS")
	if f.SessionBus == "" && f.UID > 0 {
		p := "/run/user/" + strconv.Itoa(f.UID) + "/bus"
		if _, err := os.Stat(p); err == nil {
			f.SessionBus = "unix:path=" + p
		}
	}
	if st, err := os.Stat("/run/systemd/system"); err == nil && st.IsDir() {
		f.Systemd = true
	}
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if data, err := d.readFile(p); err == nil && len(bytes.TrimSpace(data)) > 0 {
			f.MachineID = HashMachineID(string(bytes.TrimSpace(data)))
			break
		}
	}
	switch {
	case f.Is("debian"):
		f.SystemPM = "apt"
	case f.Is("fedora", "rhel", "centos"):
		if _, err := d.lookPath("dnf5"); err == nil {
			f.SystemPM = "dnf5"
		} else {
			f.SystemPM = "dnf"
		}
	}
}

func (d detector) darwin(ctx context.Context, f *Facts) {
	f.Distro = "macos"
	if out, err := d.run(ctx, "sw_vers", "-productVersion"); err == nil {
		f.Version = strings.TrimSpace(string(out))
	}
	f.Desktop = "aqua"
	if out, err := d.run(ctx, "ioreg", "-rd1", "-c", "IOPlatformExpertDevice"); err == nil {
		for line := range strings.SplitSeq(string(out), "\n") {
			if strings.Contains(line, "IOPlatformUUID") {
				if _, v, ok := strings.Cut(line, "="); ok {
					f.MachineID = HashMachineID(strings.Trim(strings.TrimSpace(v), `"`))
				}
			}
		}
	}
}

func (d detector) brewPrefix() string {
	if p, err := d.lookPath("brew"); err == nil {
		return filepath.Dir(filepath.Dir(p))
	}
	for _, p := range []string{"/opt/homebrew", "/usr/local", "/home/linuxbrew/.linuxbrew"} {
		if st, err := os.Stat(filepath.Join(p, "bin", "brew")); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// HashMachineID returns the form stored in state: never the raw id.
func HashMachineID(id string) string {
	sum := sha256.Sum256([]byte("msw:" + id))
	return "sha256:" + hex.EncodeToString(sum[:])[:32]
}

func desktopName(xdg, session string) string {
	v := xdg
	if v == "" {
		v = session
	}
	if v == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(v), "gnome") {
		return "gnome"
	}
	first, _, _ := strings.Cut(v, ":")
	return strings.ToLower(first)
}

// ParseOSRelease parses /etc/os-release style KEY=value lines.
func ParseOSRelease(data []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if uq, err := strconv.Unquote(v); err == nil {
			v = uq
		} else {
			v = strings.Trim(v, `"'`)
		}
		out[k] = v
	}
	return out
}

// Is reports whether the distro ID or one of ID_LIKE matches any name.
func (f Facts) Is(names ...string) bool {
	for _, n := range names {
		if f.Distro == n || slices.Contains(f.IDLike, n) {
			return true
		}
	}
	return false
}

// DistroCandidates is the lookup order for per-distro names: ID, then ID_LIKE, then the OS.
func (f Facts) DistroCandidates() []string {
	out := []string{}
	if f.Distro != "" {
		out = append(out, f.Distro)
	}
	out = append(out, f.IDLike...)
	out = append(out, f.OS)
	if f.OS == "darwin" {
		out = append(out, "macos")
	}
	return out
}

// debArch maps GOARCH to dpkg architecture names.
func (f Facts) debArch() string {
	switch f.Arch {
	case "386":
		return "i386"
	case "arm":
		return "armhf"
	case "ppc64le":
		return "ppc64el"
	}
	return f.Arch
}

// Value returns a fact by its variable name (${facts.<name>}).
func (f Facts) Value(name string) (string, bool) {
	switch name {
	case "os":
		return f.OS, true
	case "distro":
		return f.Distro, true
	case "codename":
		return f.Codename, true
	case "version":
		return f.Version, true
	case "arch":
		return f.Arch, true
	case "deb_arch":
		return f.debArch(), true
	case "desktop":
		return f.Desktop, true
	case "hostname":
		return f.Hostname, true
	case "user":
		return f.User, true
	case "home":
		return f.Home, true
	case "uid":
		return strconv.Itoa(f.UID), true
	case "brew_prefix":
		return f.BrewPrefix, true
	case "wsl":
		return strconv.FormatBool(f.WSL), true
	case "spec":
		return f.Spec, true
	}
	return "", false
}
