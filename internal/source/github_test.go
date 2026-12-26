package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/facts"
	"msw/internal/spec"
)

const specURL = "https://github.com/me/ws/blob/main/debian.yaml"

func ghOpts(f *fakeForge, cache string, c *clock) Options {
	return Options{
		CacheDir:       cache,
		AllowHTTP:      true,
		GitHubAPI:      f.srv.URL + "/api",
		GitHubCodeload: f.srv.URL + "/codeload",
		Getenv:         func(string) string { return "" },
		Now:            c.now,
		Warn:           func(s string) {},
	}
}

func resolveOne(t *testing.T, r *Resolver, from *spec.Loc, ref string) spec.Loc {
	t.Helper()
	locs, err := r.Resolve(context.Background(), from, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(locs) != 1 {
		t.Fatalf("%s: want one location, got %d", ref, len(locs))
	}
	return locs[0]
}

func TestGitHubSnapshot(t *testing.T) {
	f := newForge(t)
	sha := f.push("me/ws", "main", specFiles)
	cache := t.TempDir()
	r := New(ghOpts(f, cache, newClock()))
	loc := resolveOne(t, r, nil, specURL)

	root := filepath.Join(cache, "github.com", "me", "ws", sha)
	if loc.Root != root || loc.Path != filepath.Join(root, "debian.yaml") {
		t.Fatalf("loc: %+v", loc)
	}
	want := spec.RemoteInfo{URL: specURL, Ref: "main", Commit: sha, Key: "github.com/me/ws", Rel: "debian.yaml"}
	if *loc.Remote != want {
		t.Fatalf("remote: %+v", *loc.Remote)
	}
	if loc.Display != "github.com/me/ws@"+sha[:7]+"/debian.yaml" {
		t.Fatalf("display: %q", loc.Display)
	}
	if data, err := os.ReadFile(filepath.Join(root, "files/a/b.txt")); err != nil || string(data) != "hello\n" {
		t.Fatalf("snapshot content: %q %v", data, err)
	}
	if st, err := os.Stat(filepath.Join(root, "bin/run.sh")); err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("exec bit: %v %v", st, err)
	}
	if st, err := os.Stat(filepath.Join(root, "debian.yaml")); err != nil || st.Mode().Perm()&0o111 != 0 {
		t.Fatalf("plain file mode: %v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(root, "pax_global_header")); err == nil {
		t.Fatal("pax header extracted as a file")
	}

	snaps := r.Snapshots()
	if len(snaps) != 1 || snaps[0] != want {
		t.Fatalf("snapshots: %+v", snaps)
	}
	resolveOne(t, r, nil, "https://github.com/me/ws/blob/main/layers/x.yaml")
	if n := f.count("resolve:"); n != 1 {
		t.Fatalf("a ref is resolved once per run, got %d calls", n)
	}
	if len(r.Snapshots()) != 1 {
		t.Fatalf("snapshots: %+v", r.Snapshots())
	}
}

func TestSnapshotRelativeReferences(t *testing.T) {
	f := newForge(t)
	sha := f.push("me/ws", "main", specFiles)
	r := New(ghOpts(f, t.TempDir(), newClock()))
	root := resolveOne(t, r, nil, specURL)

	x := resolveOne(t, r, &root, "layers/x.yaml")
	if x.Remote.Rel != "layers/x.yaml" || x.Remote.Commit != sha || x.Root != root.Root || x.Path != filepath.Join(root.Root, "layers", "x.yaml") {
		t.Fatalf("include: %+v %+v", x, x.Remote)
	}
	back := resolveOne(t, r, &x, "../files/a/b.txt")
	if back.Remote.Rel != "files/a/b.txt" {
		t.Fatalf("relative to layer: %+v", back.Remote)
	}
	globbed, err := r.Resolve(context.Background(), &root, "layers/*.yaml")
	if err != nil || len(globbed) != 2 || globbed[0].Remote.Rel != "layers/x.yaml" || globbed[1].Remote.Rel != "layers/y.yaml" {
		t.Fatalf("glob: %+v %v", globbed, err)
	}
	for ref, want := range map[string]string{
		"/etc/passwd":      "cannot reference the local path",
		"~/.ssh/id_rsa":    "cannot reference the local path",
		"../../etc/passwd": "escapes the snapshot",
		"missing.yaml":     "not found in snapshot",
	} {
		if _, err := r.Resolve(context.Background(), &root, ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", ref, want, err)
		}
	}
	if _, err := r.Resolve(context.Background(), nil, "https://github.com/me/ws/blob/main/nope.yaml"); err == nil || !strings.Contains(err.Error(), "not found in snapshot") {
		t.Errorf("missing file: %v", err)
	}
}

func TestLoadRemoteSpec(t *testing.T) {
	f := newForge(t)
	f.push("me/ws", "main", specFiles)
	r := New(ghOpts(f, t.TempDir(), newClock()))
	fx := facts.Facts{OS: "linux", Distro: "debian", Arch: "amd64", Hostname: "h", User: "u", Home: "/home/u"}
	s, err := spec.Load(context.Background(), specURL, spec.Options{Facts: fx, Resolver: r, Env: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Files.User) != 1 {
		t.Fatalf("files: %+v", s.Files.User)
	}
	for _, e := range s.Files.User {
		if e.Src.Remote == nil || e.Src.Remote.Rel != "files/a/b.txt" {
			t.Fatalf("file source: %+v", e.Src)
		}
		if err := r.Materialize(context.Background(), e.Src); err != nil {
			t.Fatalf("materialize is a no-op for snapshots: %v", err)
		}
		if _, err := os.Stat(e.Src.Path); err != nil {
			t.Fatal(err)
		}
	}
}

// Branch names may contain slashes, so .../blob/feature/x/debian.yaml is
// ambiguous: the commits API is asked for "feature", then "feature/x", ...
// and the first ref it knows wins.
func TestGitHubAmbiguousRef(t *testing.T) {
	f := newForge(t)
	sha := f.push("me/ws", "feature/x", specFiles)
	c := newClock()
	cache := t.TempDir()
	r := New(ghOpts(f, cache, c))
	loc := resolveOne(t, r, nil, "https://github.com/me/ws/blob/feature/x/layers/x.yaml")
	if loc.Remote.Ref != "feature/x" || loc.Remote.Rel != "layers/x.yaml" || loc.Remote.Commit != sha {
		t.Fatalf("remote: %+v", loc.Remote)
	}
	if f.count("resolve:me/ws@feature") != 2 || f.count("resolve:me/ws@feature/x") != 1 {
		t.Fatalf("calls: %v", f.calls)
	}

	f.reset()
	r2 := New(ghOpts(f, cache, c))
	loc = resolveOne(t, r2, nil, "https://github.com/me/ws/blob/feature/x/debian.yaml")
	if loc.Remote.Ref != "feature/x" || loc.Remote.Rel != "debian.yaml" || len(f.calls) != 0 {
		t.Fatalf("cached ambiguous ref: %+v calls %v", loc.Remote, f.calls)
	}

	if _, err := r.Resolve(context.Background(), nil, "https://github.com/me/ws/blob/nope/x/debian.yaml"); err == nil ||
		!strings.Contains(err.Error(), `ref "nope", "nope/x" not found`) || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Fatalf("unknown ref: %v", err)
	}
}

func TestGitHubCommitPinningAndRefCache(t *testing.T) {
	f := newForge(t)
	shaA := f.push("me/ws", "main", specFiles)
	c := newClock()
	cache := t.TempDir()
	opts := ghOpts(f, cache, c)

	r := New(opts)
	if got := resolveOne(t, r, nil, specURL).Remote.Commit; got != shaA {
		t.Fatalf("first run: %s", got)
	}
	shaB := f.push("me/ws", "main", withFiles(map[string]string{"layers/x.yaml": "---\nkind: \"layer\"\nversion: 1\nvars: {}\n"}))

	t.Run("within TTL the cached resolution is reused", func(t *testing.T) {
		f.reset()
		c.add(4 * time.Minute)
		if got := resolveOne(t, New(opts), nil, specURL).Remote.Commit; got != shaA || len(f.calls) != 0 {
			t.Fatalf("got %s, calls %v", got, f.calls)
		}
	})
	t.Run("refresh re-resolves", func(t *testing.T) {
		f.reset()
		o := opts
		o.Refresh = true
		rr := New(o)
		if got := resolveOne(t, rr, nil, specURL).Remote.Commit; got != shaB {
			t.Fatalf("got %s", got)
		}
		if f.count("resolve:") != 1 || f.count("download:") != 1 {
			t.Fatalf("calls %v", f.calls)
		}
		resolveOne(t, rr, nil, specURL)
		if f.count("resolve:") != 1 {
			t.Fatalf("one resolution per run: %v", f.calls)
		}
	})
	t.Run("pins replay the recorded commit after the branch moved", func(t *testing.T) {
		f.reset()
		o := opts
		o.Refresh = true
		o.Pins = PinsFor([]spec.RemoteInfo{{URL: specURL, Ref: "main", Commit: shaA}})
		loc := resolveOne(t, New(o), nil, specURL)
		if loc.Remote.Commit != shaA || loc.Remote.Ref != "main" || len(f.calls) != 0 {
			t.Fatalf("got %+v, calls %v", loc.Remote, f.calls)
		}
		if err := os.RemoveAll(filepath.Join(cache, "github.com/me/ws", shaA)); err != nil {
			t.Fatal(err)
		}
		loc = resolveOne(t, New(o), nil, specURL)
		if loc.Remote.Commit != shaA || f.count("resolve:") != 0 || f.count("download:me/ws@"+shaA) != 1 {
			t.Fatalf("got %+v, calls %v", loc.Remote, f.calls)
		}
	})
	t.Run("an expired resolution is refreshed", func(t *testing.T) {
		f.reset()
		c.add(6 * time.Minute)
		if got := resolveOne(t, New(opts), nil, specURL).Remote.Commit; got != shaB || f.count("resolve:") != 1 || f.count("download:") != 0 {
			t.Fatalf("got %s, calls %v", got, f.calls)
		}
	})
	t.Run("a full SHA needs no API call", func(t *testing.T) {
		f.reset()
		loc := resolveOne(t, New(opts), nil, "https://github.com/me/ws/blob/"+shaA+"/debian.yaml")
		if loc.Remote.Commit != shaA || loc.Remote.Ref != shaA || len(f.calls) != 0 {
			t.Fatalf("got %+v, calls %v", loc.Remote, f.calls)
		}
	})
	t.Run("offline uses the newest cached snapshot", func(t *testing.T) {
		f.reset()
		c.add(time.Hour)
		o := opts
		o.Offline = true
		var warnings []string
		o.Warn = func(s string) { warnings = append(warnings, s) }
		if got := resolveOne(t, New(o), nil, specURL).Remote.Commit; got != shaB || len(f.calls) != 0 {
			t.Fatalf("got %s, calls %v", got, f.calls)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "offline") || !strings.Contains(warnings[0], shaB[:7]) {
			t.Fatalf("warnings: %q", warnings)
		}
		if err := os.RemoveAll(filepath.Join(cache, "github.com/me/ws", shaB)); err != nil {
			t.Fatal(err)
		}
		if got := resolveOne(t, New(o), nil, specURL).Remote.Commit; got != shaA {
			t.Fatalf("fallback to an older snapshot of the ref: %s", got)
		}
		if _, err := New(o).Resolve(context.Background(), nil, "https://github.com/me/other/blob/main/debian.yaml"); err == nil || !strings.Contains(err.Error(), "offline: no cached snapshot") {
			t.Fatalf("uncached offline: %v", err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("offline made calls: %v", f.calls)
		}
	})
}

func TestGitHubPinByKeyChoosesSplit(t *testing.T) {
	f := newForge(t)
	sha := f.push("me/ws", "feature/x", specFiles)
	o := ghOpts(f, t.TempDir(), newClock())
	o.Pins = map[string]string{"github.com/me/ws": sha}
	loc := resolveOne(t, New(o), nil, "https://github.com/me/ws/blob/feature/x/debian.yaml")
	if loc.Remote.Commit != sha || loc.Remote.Ref != "feature/x" || loc.Remote.Rel != "debian.yaml" || f.count("resolve:") != 0 {
		t.Fatalf("got %+v, calls %v", loc.Remote, f.calls)
	}
	o.Pins = map[string]string{"github.com/me/ws": "main"}
	if _, err := New(o).Resolve(context.Background(), nil, specURL); err == nil || !strings.Contains(err.Error(), "not a full commit SHA") {
		t.Fatalf("bad pin: %v", err)
	}
}

func TestPrivateRepoUsesToken(t *testing.T) {
	f := newForge(t)
	f.token = "ghp_TESTSECRET1234567890"
	f.push("me/ws", "main", specFiles)
	o := ghOpts(f, t.TempDir(), newClock())
	if _, err := New(o).Resolve(context.Background(), nil, specURL); err == nil || !strings.Contains(err.Error(), "set MSW_GITHUB_TOKEN or GITHUB_TOKEN") {
		t.Fatalf("without token: %v", err)
	}
	o.Getenv = func(k string) string {
		if k == "GITHUB_TOKEN" {
			return f.token
		}
		return ""
	}
	loc := resolveOne(t, New(o), nil, specURL)
	if f.count("download:") == 0 || loc.Remote.Commit == "" {
		t.Fatalf("calls %v", f.calls)
	}
}
