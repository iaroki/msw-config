package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type tarEntry struct {
	hdr  tar.Header
	body string
}

func rawTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = int64(len(e.body))
		}
		if h.Mode == 0 && h.Typeflag != tar.TypeXGlobalHeader {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// repoTarGz builds an archive the way GitHub and GitLab do: a pax global
// header, then everything under one top-level directory.
func repoTarGz(t *testing.T, top string, files map[string]string) []byte {
	t.Helper()
	entries := []tarEntry{
		{hdr: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": top}}},
		{hdr: tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755}},
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	dirs := map[string]bool{}
	for _, n := range names {
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			if !dirs[d] {
				dirs[d] = true
				entries = append(entries, tarEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: top + "/" + d + "/", Mode: 0o755}})
			}
		}
		mode := int64(0o644)
		if strings.HasSuffix(n, ".sh") {
			mode = 0o755
		}
		entries = append(entries, tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: top + "/" + n, Mode: mode}, body: files[n]})
	}
	return rawTarGz(t, entries)
}

type fakeRepo struct {
	refs    map[string]string
	commits map[string]map[string]string
}

// fakeForge serves the GitHub API and codeload, and the GitLab API, from memory.
type fakeForge struct {
	t     *testing.T
	mu    sync.Mutex
	repos map[string]*fakeRepo
	token string
	calls []string
	srv   *httptest.Server
}

func newForge(t *testing.T) *fakeForge {
	f := &fakeForge{t: t, repos: map[string]*fakeRepo{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeForge) push(repo, ref string, files map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := f.repos[repo]
	if rp == nil {
		rp = &fakeRepo{refs: map[string]string{}, commits: map[string]map[string]string{}}
		f.repos[repo] = rp
	}
	h := sha1.New()
	h.Write([]byte(repo + "\x00" + ref + "\x00" + time.Now().String()))
	for _, k := range slices.Sorted(maps.Keys(files)) {
		h.Write([]byte(k + "\x00" + files[k] + "\x00"))
	}
	sha := hex.EncodeToString(h.Sum(nil))
	rp.commits[sha] = files
	rp.refs[ref] = sha
	return sha
}

func (f *fakeForge) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeForge) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeForge) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *fakeForge) lookup(repo, ref string) (string, map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := f.repos[repo]
	if rp == nil {
		return "", nil
	}
	if files, ok := rp.commits[ref]; ok {
		return ref, files
	}
	sha, ok := rp.refs[ref]
	if !ok {
		return "", nil
	}
	return sha, rp.commits[sha]
}

func segments(r *http.Request) []string {
	var out []string
	for s := range strings.SplitSeq(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		u, err := url.PathUnescape(s)
		if err != nil {
			u = s
		}
		out = append(out, u)
	}
	return out
}

func (f *fakeForge) authorized(r *http.Request, gitlab bool) bool {
	if f.token == "" {
		return true
	}
	if gitlab {
		return r.Header.Get("Private-Token") == f.token
	}
	return r.Header.Get("Authorization") == "Bearer "+f.token
}

func (f *fakeForge) serve(w http.ResponseWriter, r *http.Request) {
	s := segments(r)
	switch {
	case len(s) >= 6 && s[0] == "api" && s[1] == "repos" && s[4] == "commits":
		repo, ref := s[2]+"/"+s[3], strings.Join(s[5:], "/")
		f.record("resolve:" + repo + "@" + ref)
		if repo == "me/leaky" {
			http.Error(w, `{"message":"Bad credentials: `+r.Header.Get("Authorization")+`"}`, http.StatusUnauthorized)
			return
		}
		sha, _ := f.lookup(repo, ref)
		if sha == "" || !f.authorized(r, false) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		if r.Header.Get("Accept") != "application/vnd.github.sha" {
			http.Error(w, "want the sha media type", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(sha))
	case len(s) == 6 && s[0] == "api" && s[1] == "repos" && s[4] == "tarball":
		f.tarball(w, r, s[2]+"/"+s[3], s[5], f.authorized(r, false))
	case len(s) == 5 && s[0] == "codeload" && s[3] == "tar.gz":
		f.tarball(w, r, s[1]+"/"+s[2], s[4], f.token == "")
	case len(s) >= 7 && s[0] == "api" && s[1] == "v4" && s[2] == "projects" && s[4] == "repository" && s[5] == "commits":
		repo, ref := s[3], strings.Join(s[6:], "/")
		f.record("resolve:" + repo + "@" + ref)
		sha, _ := f.lookup(repo, ref)
		if sha == "" || !f.authorized(r, true) {
			http.Error(w, `{"message":"404 Not Found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": sha, "short_id": sha[:8]})
	case len(s) == 6 && s[0] == "api" && s[1] == "v4" && s[2] == "projects" && s[5] == "archive.tar.gz":
		f.tarball(w, r, s[3], r.URL.Query().Get("sha"), f.authorized(r, true))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeForge) tarball(w http.ResponseWriter, _ *http.Request, repo, sha string, ok bool) {
	f.record("download:" + repo + "@" + sha)
	got, files := f.lookup(repo, sha)
	if !ok || got != sha || files == nil {
		http.NotFound(w, nil)
		return
	}
	top := strings.ReplaceAll(repo, "/", "-") + "-" + sha[:7]
	_, _ = w.Write(repoTarGz(f.t, top, files))
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

func newClock() *clock { return &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)} }

var specFiles = map[string]string{
	"debian.yaml":   "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"layers/x.yaml\"\nfiles:\n  user:\n    \"files/a/b.txt\":\n      dest: \"~/b.txt\"\n",
	"layers/x.yaml": "---\nkind: \"layer\"\nversion: 1\n",
	"layers/y.yaml": "---\nkind: \"layer\"\nversion: 1\n",
	"files/a/b.txt": "hello\n",
	"bin/run.sh":    "#!/bin/sh\n",
}

func withFiles(extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range specFiles {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}
