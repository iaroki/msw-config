package source

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/spec"
)

func TestListAndCleanCache(t *testing.T) {
	f := newForge(t)
	shaA := f.push("me/ws", "main", specFiles)
	shaB := f.push("me/ws", "dev", specFiles)
	shaC := f.push("me/other", "main", specFiles)
	cache := t.TempDir()
	r := New(ghOpts(f, cache, newClock()))
	resolveOne(t, r, nil, specURL)
	resolveOne(t, r, nil, "https://github.com/me/ws/blob/dev/debian.yaml")
	resolveOne(t, r, nil, "https://github.com/me/other/blob/main/debian.yaml")

	srv, _ := newFileServer(t, map[string]string{"x.yaml": "abc"})
	resolveOne(t, New(Options{CacheDir: cache, HTTPClient: srv.Client()}), nil, srv.URL+"/x.yaml")
	host := strings.TrimPrefix(srv.URL, "https://")

	now := time.Now()
	old := now.Add(-48 * time.Hour)
	set := func(p string, at time.Time) {
		t.Helper()
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	set(filepath.Join(cache, "github.com/me/ws", shaA), old)
	set(filepath.Join(cache, "github.com/me/ws", shaB), now)
	set(filepath.Join(cache, "github.com/me/other", shaC), old)
	set(filepath.Join(cache, httpsDir, host, "x.yaml"), old)
	stale := filepath.Join(cache, "github.com/me/ws", ".tmp-123")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	set(stale, old)

	entries, err := ListCache(cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries: %+v", entries)
	}
	byCommit := map[string]CacheEntry{}
	for _, e := range entries {
		byCommit[e.Key+"@"+e.Commit] = e
	}
	a, ok := byCommit["github.com/me/ws@"+shaA]
	if !ok || a.Size == 0 || !a.ModTime.Equal(old) || a.Path != filepath.Join(cache, "github.com/me/ws", shaA) {
		t.Fatalf("entry: %+v", a)
	}
	if h, ok := byCommit[host+"@"]; !ok || h.Size != 3 {
		t.Fatalf("plain HTTPS entry: %+v", entries)
	}

	removed, err := CleanCache(cache, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 {
		t.Fatalf("removed: %+v", removed)
	}
	left, err := ListCache(cache)
	if err != nil || len(left) != 1 || left[0].Commit != shaB {
		t.Fatalf("left: %+v %v", left, err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("stale temporary directory kept")
	}
	if _, err := os.Stat(filepath.Join(cache, "github.com/me/other")); err == nil {
		t.Fatal("empty key directory kept")
	}
	if _, err := os.Stat(filepath.Join(cache, "github.com/me/ws", metaFile)); err != nil {
		t.Fatal("ref cache of a key with snapshots removed")
	}

	if entries, err := ListCache(filepath.Join(cache, "missing")); err != nil || len(entries) != 0 {
		t.Fatalf("missing dir: %v %v", entries, err)
	}
}

func TestStatePath(t *testing.T) {
	home, _ := os.UserHomeDir()
	cases := []struct {
		dir  string
		ri   spec.RemoteInfo
		want string
	}{
		{"/state", spec.RemoteInfo{Key: "github.com/me/ws", Rel: "debian.yaml"}, "/state/remote/github.com/me/ws/debian.state.yaml"},
		{"/state", spec.RemoteInfo{Key: "gitlab.com/grp/sub/ws", Rel: "hosts/box.sops.yaml"}, "/state/remote/gitlab.com/grp/sub/ws/hosts/box.state.yaml"},
		{"/state", spec.RemoteInfo{Key: "example.com", Rel: "specs/debian.yml"}, "/state/remote/example.com/specs/debian.state.yaml"},
		{"/state", spec.RemoteInfo{URL: "https://github.com/me/ws/blob/main/a/debian.yaml"}, "/state/remote/github.com/me/ws/a/debian.state.yaml"},
		{"/state", spec.RemoteInfo{Key: "github.com/me/ws", Rel: "../../etc/debian.yaml"}, "/state/remote/github.com/me/ws/etc/debian.state.yaml"},
		{"", spec.RemoteInfo{Key: "github.com/me/ws", Rel: "debian.yaml"}, filepath.Join(home, ".local/state/msw/remote/github.com/me/ws/debian.state.yaml")},
	}
	for _, c := range cases {
		if got := StatePath(c.dir, c.ri); got != c.want {
			t.Errorf("StatePath(%q, %+v) = %q, want %q", c.dir, c.ri, got, c.want)
		}
	}
}

func TestPinsFor(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pins := PinsFor([]spec.RemoteInfo{
		{URL: "https://github.com/me/ws/blob/main/debian.yaml", Ref: "main", Commit: a},
		{Key: "github.com/me/layers", Ref: "v1", Commit: a},
		{Key: "github.com/me/layers", Ref: "v2", Commit: b},
		{Key: "example.com", Rel: "x.yaml"},
	})
	want := map[string]string{
		"github.com/me/ws@main":   a,
		"github.com/me/ws":        a,
		"github.com/me/layers@v1": a,
		"github.com/me/layers@v2": b,
	}
	if len(pins) != len(want) {
		t.Fatalf("pins: %v", pins)
	}
	for k, v := range want {
		if pins[k] != v {
			t.Errorf("%s: got %q", k, pins[k])
		}
	}
}
