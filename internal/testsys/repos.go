package testsys

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"msw/internal/runner"
)

// Repos simulates the commands the repos module runs: install and rm on real files,
// rpm --import, and dnf copr, config-manager, repolist and makecache.
type Repos struct {
	// Root is where copr repo files are created; it must match the module's Root.
	Root string
	mu   sync.Mutex
	// Known maps distro repo ids to their enabled flag.
	Known map[string]bool
	// Imported holds the content of every file passed to rpm --import.
	Imported [][]byte
	// Makecache lists the repo ids passed to makecache --repo.
	Makecache []string
}

func NewRepos(root string) *Repos {
	return &Repos{Root: root, Known: map[string]bool{}}
}

// Wire registers the commands on a fake runner.
func (r *Repos) Wire(f *runner.Fake) *runner.Fake {
	f.OnFunc("install", func(c runner.Cmd) (runner.Output, error) { return runner.Output{}, install(c.Argv) })
	f.OnFunc("rm", func(c runner.Cmd) (runner.Output, error) { return runner.Output{}, rm(c.Argv) })
	f.OnFunc("rpm --import", func(c runner.Cmd) (runner.Output, error) { return runner.Output{}, r.rpmImport(c.Argv) })
	for _, bin := range []string{"dnf", "dnf5"} {
		f.OnFunc(bin+" copr", func(c runner.Cmd) (runner.Output, error) { return runner.Output{}, r.copr(c.Argv) })
		f.OnFunc(bin+" config-manager", func(c runner.Cmd) (runner.Output, error) { return runner.Output{}, r.configManager(c.Argv) })
		f.OnFunc(bin+" repolist", func(runner.Cmd) (runner.Output, error) { return runner.Output{Stdout: []byte(r.repolist())}, nil })
		f.OnFunc(bin+" makecache", func(c runner.Cmd) (runner.Output, error) { r.makecache(c.Argv); return runner.Output{}, nil })
	}
	return f
}

func fail(c []string, msg string) error {
	return &runner.ExitError{Cmd: strings.Join(c, " "), Code: 1, Stderr: msg}
}

// install handles "install -D -m MODE -o U -g G SRC DEST"; owners are ignored.
func install(argv []string) error {
	mode := os.FileMode(0o755)
	var pos []string
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "-D":
		case "-m":
			i++
			m, err := strconv.ParseUint(argv[i], 8, 32)
			if err != nil {
				return fail(argv, "invalid mode")
			}
			mode = os.FileMode(m)
		case "-o", "-g":
			i++
		default:
			pos = append(pos, argv[i])
		}
	}
	if len(pos) != 2 {
		return fail(argv, "want SRC DEST")
	}
	data, err := os.ReadFile(pos[0])
	if err != nil {
		return fail(argv, err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(pos[1]), 0o755); err != nil {
		return err
	}
	_ = os.Remove(pos[1])
	if err := os.WriteFile(pos[1], data, mode); err != nil {
		return err
	}
	return os.Chmod(pos[1], mode)
}

func rm(argv []string) error {
	for _, p := range argv[1:] {
		if strings.HasPrefix(p, "-") {
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fail(argv, err.Error())
		}
	}
	return nil
}

func (r *Repos) rpmImport(argv []string) error {
	data, err := os.ReadFile(argv[len(argv)-1])
	if err != nil {
		return fail(argv, err.Error())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Imported = append(r.Imported, data)
	return nil
}

// CoprFile is the repo file dnf copr enable writes for owner/project.
func (r *Repos) CoprFile(project string) string {
	owner, name, _ := strings.Cut(project, "/")
	if g, ok := strings.CutPrefix(owner, "@"); ok {
		owner = "group_" + g
	}
	return filepath.Join(r.Root, "etc/yum.repos.d", "_copr:copr.fedorainfracloud.org:"+owner+":"+name+".repo")
}

func (r *Repos) copr(argv []string) error {
	if len(argv) < 4 {
		return fail(argv, "usage")
	}
	project := argv[len(argv)-1]
	p := r.CoprFile(project)
	switch argv[2] {
	case "enable":
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "_"), ".repo")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte("["+id+"]\nname=Copr repo for "+project+"\nenabled=1\n"), 0o644)
	case "remove":
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return fail(argv, "unsupported copr command")
}

func (r *Repos) configManager(argv []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	set := func(id string, on bool) error {
		if _, ok := r.Known[id]; !ok {
			return fail(argv, "No matching repo to modify: "+id)
		}
		r.Known[id] = on
		return nil
	}
	switch argv[2] {
	case "--set-enabled", "--set-disabled":
		for _, id := range argv[3:] {
			if err := set(id, argv[2] == "--set-enabled"); err != nil {
				return err
			}
		}
		return nil
	case "setopt":
		for _, kv := range argv[3:] {
			k, v, _ := strings.Cut(kv, "=")
			id, ok := strings.CutSuffix(k, ".enabled")
			if !ok {
				return fail(argv, "unsupported option "+k)
			}
			if err := set(id, v == "1"); err != nil {
				return err
			}
		}
		return nil
	}
	return fail(argv, "unsupported config-manager command")
}

func (r *Repos) repolist() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.Known))
	for id, on := range r.Known {
		if on {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var b strings.Builder
	b.WriteString("repo id                         repo name\n")
	for _, id := range ids {
		fmt.Fprintf(&b, "%-31s %s\n", id, "Repo "+id)
	}
	return b.String()
}

func (r *Repos) makecache(argv []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, a := range argv {
		if a == "--repo" && i+1 < len(argv) {
			r.Makecache = append(r.Makecache, argv[i+1])
		}
	}
}

// Enabled reports a distro repo's enabled flag.
func (r *Repos) Enabled(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Known[id]
}
