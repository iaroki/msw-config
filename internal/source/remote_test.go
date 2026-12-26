package source

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/spec"
)

func TestGitLab(t *testing.T) {
	f := newForge(t)
	f.token = "glpat-TESTSECRET123456"
	sha := f.push("grp/sub/ws", "release/1", specFiles)
	o := ghOpts(f, t.TempDir(), newClock())
	o.GitLabAPI = map[string]string{"git.example.com": f.srv.URL + "/api/v4"}
	o.Getenv = func(k string) string {
		if k == "GITLAB_TOKEN" {
			return f.token
		}
		return ""
	}
	r := New(o)
	loc := resolveOne(t, r, nil, "https://git.example.com/grp/sub/ws/-/blob/release/1/debian.yaml")
	want := spec.RemoteInfo{URL: "https://git.example.com/grp/sub/ws/-/blob/release/1/debian.yaml", Ref: "release/1", Commit: sha, Key: "git.example.com/grp/sub/ws", Rel: "debian.yaml"}
	if *loc.Remote != want {
		t.Fatalf("remote: %+v", *loc.Remote)
	}
	if loc.Root != filepath.Join(o.CacheDir, "git.example.com", "grp", "sub", "ws", sha) {
		t.Fatalf("root: %s", loc.Root)
	}
	if f.count("resolve:grp/sub/ws@release") != 2 || f.count("download:grp/sub/ws@"+sha) != 1 {
		t.Fatalf("calls: %v", f.calls)
	}
	x := resolveOne(t, r, &loc, "layers/x.yaml")
	if x.Remote.Commit != sha || x.Remote.Rel != "layers/x.yaml" {
		t.Fatalf("include: %+v", x.Remote)
	}
}

func TestGitLabTokenOnlyForTrustedHosts(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Private-Token"))
		http.NotFound(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	o := Options{CacheDir: t.TempDir(), AllowHTTP: true, Warn: func(string) {}, Getenv: func(k string) string {
		if k == "GITLAB_TOKEN" {
			return "glpat-SHOULDNOTLEAK"
		}
		return ""
	}}
	_, err := New(o).Resolve(context.Background(), nil, "http://"+host+"/o/r/-/blob/main/x.yaml")
	if err == nil || len(got) == 0 {
		t.Fatalf("want a not-found error after a request, got %v", err)
	}
	for _, h := range got {
		if h != "" {
			t.Fatalf("token sent to an untrusted host: %q", h)
		}
	}
	got = nil
	o.Getenv = func(k string) string {
		switch k {
		case "GITLAB_TOKEN":
			return "glpat-TRUSTEDHOST"
		case "MSW_GITLAB_HOST":
			return "http://" + host
		}
		return ""
	}
	_, _ = New(o).Resolve(context.Background(), nil, "http://"+host+"/o/r/-/blob/main/x.yaml")
	if len(got) == 0 || got[0] != "glpat-TRUSTEDHOST" {
		t.Fatalf("token not sent to MSW_GITLAB_HOST: %q", got)
	}
}

func newFileServer(t *testing.T, files map[string]string) (*httptest.Server, *[]string) {
	t.Helper()
	var hits []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		body, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestPlainHTTPS(t *testing.T) {
	files := map[string]string{}
	for k, v := range specFiles {
		files["specs/"+k] = v
	}
	srv, hits := newFileServer(t, files)
	cache := t.TempDir()
	c := newClock()
	o := Options{CacheDir: cache, HTTPClient: srv.Client(), Now: c.now, Warn: func(string) {}, Getenv: func(string) string { return "" }}
	r := New(o)
	host := strings.TrimPrefix(srv.URL, "https://")
	root := resolveOne(t, r, nil, srv.URL+"/specs/debian.yaml")
	if root.Remote.Commit != "" || root.Remote.Key != host || root.Remote.Rel != "specs/debian.yaml" || root.Display != host+"/specs/debian.yaml" {
		t.Fatalf("root: %+v %+v", root, root.Remote)
	}
	if data, err := os.ReadFile(root.Path); err != nil || string(data) != specFiles["debian.yaml"] {
		t.Fatalf("content: %q %v", data, err)
	}

	x := resolveOne(t, r, &root, "layers/x.yaml")
	if x.Remote.Rel != "specs/layers/x.yaml" || x.Path != filepath.Join(cache, httpsDir, host, "specs", "layers", "x.yaml") {
		t.Fatalf("relative include: %+v %+v", x, x.Remote)
	}
	if _, err := os.Stat(x.Path); err != nil {
		t.Fatal(err)
	}
	up := resolveOne(t, r, &x, "../debian.yaml")
	if up.Remote.Rel != "specs/debian.yaml" {
		t.Fatalf("URL rules: %+v", up.Remote)
	}

	for ref, want := range map[string]string{
		"layers/*.yaml":     "globs are not supported for plain HTTPS",
		"layers/":           "directory sources are not supported",
		"/etc/passwd":       "cannot reference the local path",
		"~/x.yaml":          "cannot reference the local path",
		"../../../x.yaml":   "escapes",
		"layers/none.yaml":  "not found",
		"http://evil/x.yml": "only HTTPS",
	} {
		if _, err := r.Resolve(context.Background(), &root, ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", ref, want, err)
		}
	}

	src := root
	ri := *root.Remote
	ri.Rel = "specs/files/a/b.txt"
	src.Remote = &ri
	src.Path = filepath.Join(root.Root, "specs", "files", "a", "b.txt")
	src.Display = spec.DisplayRemote(&ri)
	if _, err := os.Stat(src.Path); err == nil {
		t.Fatal("file source fetched before Materialize")
	}
	if err := r.Materialize(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(src.Path); err != nil || string(data) != "hello\n" {
		t.Fatalf("materialized: %q %v", data, err)
	}
	dir := src
	dir.Display += "/"
	if err := r.Materialize(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "directory sources are not supported") {
		t.Fatalf("directory source: %v", err)
	}
	if err := r.Materialize(context.Background(), spec.Loc{Path: "/local"}); err != nil {
		t.Fatalf("local: %v", err)
	}

	*hits = nil
	r2 := New(o)
	resolveOne(t, r2, nil, srv.URL+"/specs/debian.yaml")
	if len(*hits) != 0 {
		t.Fatalf("within TTL the cached file is reused: %v", *hits)
	}
	o.Refresh = true
	resolveOne(t, New(o), nil, srv.URL+"/specs/debian.yaml")
	if len(*hits) != 1 {
		t.Fatalf("refresh refetches: %v", *hits)
	}
	snaps := r.Snapshots()
	if len(snaps) != 1 || snaps[0].Commit != "" || snaps[0].Rel != "specs/debian.yaml" {
		t.Fatalf("snapshots: %+v", snaps)
	}

	if _, err := New(Options{CacheDir: cache}).Resolve(context.Background(), nil, strings.Replace(srv.URL, "https", "http", 1)+"/specs/debian.yaml"); !errors.Is(err, ErrInsecure) {
		t.Fatalf("http without AllowHTTP: %v", err)
	}
}

func TestPlainHTTPSRedirectToHTTPRefused(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer plain.Close()
	tls := httptest.NewTLSServer(http.RedirectHandler(plain.URL+"/x.yaml", http.StatusFound))
	defer tls.Close()
	_, err := New(Options{CacheDir: t.TempDir(), HTTPClient: tls.Client()}).Resolve(context.Background(), nil, tls.URL+"/x.yaml")
	if err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("want redirect refusal, got %v", err)
	}
}

func TestAllowList(t *testing.T) {
	f := newForge(t)
	f.push("me/ws", "main", withFiles(map[string]string{
		"remote.yaml": "---\nkind: \"spec\"\nversion: 1\n",
	}))
	f.push("other/ws", "main", specFiles)
	o := ghOpts(f, t.TempDir(), newClock())
	o.Allow = []string{"github.com/me/*"}
	r := New(o)
	root := resolveOne(t, r, nil, specURL)
	_, err := r.Resolve(context.Background(), nil, "https://github.com/other/ws/blob/main/debian.yaml")
	if err == nil || !strings.Contains(err.Error(), "https://github.com/other/ws/blob/main/debian.yaml is not allowed by sources.allow (github.com/me/*)") {
		t.Fatalf("root: %v", err)
	}
	_, err = r.Resolve(context.Background(), &root, "https://github.com/other/ws/blob/main/layers/x.yaml")
	if err == nil || !strings.Contains(err.Error(), "not allowed by sources.allow") {
		t.Fatalf("include from a snapshot: %v", err)
	}
	if f.count("resolve:other/") != 0 {
		t.Fatalf("a disallowed source was contacted: %v", f.calls)
	}
	local := filepath.Join(t.TempDir(), "local.yaml")
	if err := os.WriteFile(local, []byte("---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(context.Background(), nil, local); err != nil {
		t.Fatalf("local files are not restricted: %v", err)
	}

	srv, hits := newFileServer(t, map[string]string{"specs/debian.yaml": "x", "specs/layers/x.yaml": "y"})
	host := strings.TrimPrefix(srv.URL, "https://")
	o2 := Options{CacheDir: t.TempDir(), HTTPClient: srv.Client(), Allow: []string{host + "/specs/debian.yaml"}}
	r2 := New(o2)
	plain := resolveOne(t, r2, nil, srv.URL+"/specs/debian.yaml")
	if _, err := r2.Resolve(context.Background(), &plain, "layers/x.yaml"); err == nil || !strings.Contains(err.Error(), "not allowed by sources.allow") {
		t.Fatalf("plain HTTPS include: %v", err)
	}
	if len(*hits) != 1 {
		t.Fatalf("hits: %v", *hits)
	}
}

func TestTokensNeverLeak(t *testing.T) {
	const tok = "ghp_NEVERLEAKTHISTOKEN0123"
	f := newForge(t)
	f.token = tok
	f.push("me/ws", "main", specFiles)
	f.push("me/leaky", "main", specFiles)
	cache := t.TempDir()
	o := ghOpts(f, cache, newClock())
	o.Getenv = func(k string) string {
		if k == "MSW_GITHUB_TOKEN" {
			return tok
		}
		return ""
	}
	var warnings []string
	o.Warn = func(s string) { warnings = append(warnings, s) }
	r := New(o)
	loc := resolveOne(t, r, nil, specURL)
	x := resolveOne(t, r, &loc, "layers/x.yaml")

	_, err := r.Resolve(context.Background(), nil, "https://github.com/me/leaky/blob/main/debian.yaml")
	if err == nil {
		t.Fatal("want an error from the leaky endpoint")
	}
	_, err2 := r.Resolve(context.Background(), nil, "https://user:"+tok+"@example.invalid/x.yaml")
	if err2 == nil {
		t.Fatal("want an error for an unreachable host")
	}
	o.Offline = true
	_, err3 := New(o).Resolve(context.Background(), nil, "https://github.com/me/none/blob/main/debian.yaml")

	texts := []string{fmt.Sprintf("%+v %+v %+v %+v", loc, *loc.Remote, x, *x.Remote), fmt.Sprintf("%+v", r.Snapshots()), err.Error(), err2.Error(), err3.Error()}
	texts = append(texts, warnings...)
	for _, s := range texts {
		if strings.Contains(s, tok) {
			t.Fatalf("token leaked: %s", s)
		}
	}
	if !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("leaky error: %v", err)
	}
	if !strings.Contains(err2.Error(), "https://user@example.invalid/x.yaml") {
		t.Fatalf("redacted URL in error: %v", err2)
	}
	err = filepath.WalkDir(cache, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), tok) {
			t.Errorf("token written to %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache, "github.com/me/ws", metaFile)); err != nil {
		t.Fatalf("ref cache missing: %v", err)
	}
}
