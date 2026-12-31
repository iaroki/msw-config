package downloads_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"msw/internal/config"
	"msw/internal/modules"
	"msw/internal/modules/downloads"
	"msw/internal/modules/modtest"
	"msw/internal/resource"
)

type entry struct {
	name string
	body string
	mode int64
	link string
}

func tgz(t *testing.T, files ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		mode := f.mode
		if mode == 0 {
			mode = 0o644
		}
		if f.link != "" {
			if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: f.link}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipOf(t *testing.T, files ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type relAsset struct {
	name   string
	data   []byte
	digest bool
}

// fakeGitHub serves releases and their assets over TLS.
type fakeGitHub struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	releases map[string][]relAsset
	latest   string
	apiCalls int
	files    map[string][]byte
}

func newGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{t: t, releases: map[string][]relAsset{}, files: map[string][]byte{}}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) publish(tag string, latest bool, assets ...relAsset) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releases[tag] = assets
	if latest {
		g.latest = tag
	}
}

func (g *fakeGitHub) file(p string, data []byte) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[p] = data
	return g.srv.URL + p
}

func (g *fakeGitHub) calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.apiCalls
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if b, ok := g.files[r.URL.Path]; ok {
		_, _ = w.Write(b)
		return
	}
	if tag, name, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/dl/"), "/"); ok && strings.HasPrefix(r.URL.Path, "/dl/") {
		for _, a := range g.releases[tag] {
			if a.name == name {
				_, _ = w.Write(a.data)
				return
			}
		}
	}
	const pre = "/repos/o/tool/releases/"
	if !strings.HasPrefix(r.URL.Path, pre) {
		http.NotFound(w, r)
		return
	}
	g.apiCalls++
	tag := strings.TrimPrefix(r.URL.Path, pre)
	if tag == "latest" {
		tag = g.latest
	} else {
		tag = strings.TrimPrefix(tag, "tags/")
	}
	assets, ok := g.releases[tag]
	if !ok {
		http.NotFound(w, r)
		return
	}
	type ja struct {
		Name   string `json:"name"`
		URL    string `json:"browser_download_url"`
		Digest string `json:"digest,omitempty"`
	}
	out := struct {
		Tag    string `json:"tag_name"`
		Assets []ja   `json:"assets"`
	}{Tag: tag}
	for _, a := range assets {
		j := ja{Name: a.name, URL: g.srv.URL + "/dl/" + tag + "/" + a.name}
		if a.digest {
			j.Digest = "sha256:" + sum(a.data)
		}
		out.Assets = append(out.Assets, j)
	}
	_ = json.NewEncoder(w).Encode(out)
}

type fixture struct {
	*modtest.Harness
	gh  *fakeGitHub
	mod *downloads.Mod
}

func setup(t *testing.T) *fixture {
	gh := newGitHub(t)
	f := &fixture{gh: gh}
	cache := filepath.Join(t.TempDir(), "cache")
	f.Harness = modtest.New(t, func() []modules.Module {
		f.mod = &downloads.Mod{API: gh.srv.URL, Client: gh.srv.Client(), CacheDir: cache, Getenv: func(string) string { return "" }}
		return []modules.Module{f.mod}
	})
	return f
}

func toolRelease(t *testing.T, version string, digest bool) []relAsset {
	return []relAsset{
		{name: "tool_" + version + "_linux_amd64.tar.gz", data: tgz(t, entry{name: "tool_" + version + "/tool", body: "tool " + version, mode: 0o755}, entry{name: "tool_" + version + "/README.md", body: "readme"}), digest: digest},
		{name: "tool_" + version + "_darwin_arm64.tar.gz", data: tgz(t, entry{name: "tool", body: "mac"}), digest: digest},
		{name: "tool_" + version + "_linux_amd64.deb", data: []byte("deb")},
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallLatestAndNoNetworkReplan(t *testing.T) {
	f := setup(t)
	f.gh.publish("v1.0.0", true, toolRelease(t, "1.0.0", true)...)
	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n")
	c := modtest.Change(t, f.Apply(), "downloads:tool")
	if c.Action != resource.Create || c.Detail != "v1.0.0" {
		t.Fatalf("install: %+v", c)
	}
	bin := f.HomePath(".local/bin/tool")
	if read(t, bin) != "tool 1.0.0" {
		t.Fatal("binary not installed")
	}
	if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	st := f.Attrs("downloads:tool")
	if st.String("version") != "v1.0.0" || st.String("asset") != "tool_1.0.0_linux_amd64.tar.gz" || st.String("tree_sha256") == "" {
		t.Fatalf("state: %v", st)
	}
	calls := f.gh.calls()
	f.gh.publish("v1.1.0", true, toolRelease(t, "1.1.0", true)...)
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("latest must not move on plan:\n%s", s)
	}
	if f.gh.calls() != calls {
		t.Fatal("re-plan of an installed latest item called the API")
	}

	e, err := f.Engine()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.mod.Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, bin) != "tool 1.1.0" {
		t.Fatal("upgrade did not install v1.1.0")
	}
	if st, _ := e.RT.State.Get(resource.Addr("downloads", "tool")); st.String("version") != "v1.1.0" {
		t.Fatalf("upgrade must record the new version: %v", st)
	}
	if err := f.Store.Save(e.RT.State, modtest.Time); err != nil {
		t.Fatal(err)
	}

	f.Setup = func(rt *modules.Runtime) {
		rt.Generation = map[resource.Address]resource.Attrs{resource.Addr("downloads", "tool"): st}
	}
	c = modtest.Change(t, f.Apply(), "downloads:tool")
	if c.Action != resource.Update || !c.Downgrade || read(t, bin) != "tool 1.0.0" {
		t.Fatalf("rollback must reinstall the recorded version: %+v %q", c, read(t, bin))
	}
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("rollback must converge:\n%s", s)
	}
}

func TestPinUpgradeDowngradeAndDrift(t *testing.T) {
	f := setup(t)
	f.gh.publish("v1.0.0", false, toolRelease(t, "1.0.0", true)...)
	f.gh.publish("v2.0.0", true, toolRelease(t, "2.0.0", true)...)
	spec := func(v string) { f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n    version: \"" + v + "\"\n") }
	spec("1.0.0")
	f.Apply()
	spec("v2.0.0")
	if c := modtest.Change(t, f.Apply(), "downloads:tool"); c.Label != "upgrade" || c.Detail != "v1.0.0 -> v2.0.0" || c.Downgrade {
		t.Fatalf("upgrade: %+v", c)
	}
	spec("v1.0.0")
	if c := modtest.Change(t, f.Apply(), "downloads:tool"); c.Label != "downgrade" || !c.Downgrade {
		t.Fatalf("downgrade: %+v", c)
	}
	bin := f.HomePath(".local/bin/tool")
	if read(t, bin) != "tool 1.0.0" {
		t.Fatal("downgrade not installed")
	}
	modtest.WriteFile(t, bin, "tampered")
	c := modtest.Change(t, f.Apply(), "downloads:tool")
	if c.Label != "repair" || !c.Drift {
		t.Fatalf("repair: %+v", c)
	}
	if read(t, bin) != "tool 1.0.0" {
		t.Fatal("repair did not restore the binary")
	}
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("after repair:\n%s", s)
	}
}

func TestChecksums(t *testing.T) {
	f := setup(t)
	rel := toolRelease(t, "1.0.0", false)
	sums := sum(rel[0].data) + "  " + rel[0].name + "\n"
	f.gh.publish("v1.0.0", true, append(rel, relAsset{name: "checksums.txt", data: []byte(sums)})...)
	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n")
	f.Apply()
	if n := f.Last.Notices(); len(n) != 0 {
		t.Fatalf("a checksums.txt verifies; notices: %v", n)
	}

	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n    sha256: \"" + strings.Repeat("0", 64) + "\"\n    dest: \"~/bin/tool\"\n")
	if _, err := f.ApplyErr(); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatch: %v", err)
	}

	g := setup(t)
	g.gh.publish("v1.0.0", true, toolRelease(t, "1.0.0", false)...)
	g.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n")
	g.Setup = func(rt *modules.Runtime) {
		rt.Config = &config.Config{Downloads: config.Downloads{RequireChecksum: true}}
	}
	if _, err := g.ApplyErr(); err == nil || !strings.Contains(err.Error(), "publishes no checksum") {
		t.Fatalf("require_checksum: %v", err)
	}
	g.Setup = nil
	g.Apply()
	n := strings.Join(g.Last.Notices(), "\n")
	if !strings.Contains(n, "publishes no checksum; recorded sha256 "+sum(toolRelease(t, "1.0.0", false)[0].data)) {
		t.Fatalf("unverified notice: %q", n)
	}
}

func TestAssetSelectionErrors(t *testing.T) {
	f := setup(t)
	rel := toolRelease(t, "1.0.0", true)
	f.gh.publish("v1.0.0", true, append(rel, relAsset{name: "tool-musl_1.0.0_linux_x86_64.tar.gz", data: rel[0].data})...)
	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n")
	if _, _, err := f.PlanErr(); err == nil || !strings.Contains(err.Error(), "several assets") {
		t.Fatalf("ambiguous: %v", err)
	}
	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n    asset: \"tool-musl_*\"\n")
	f.Apply()
	f.Spec("downloads:\n  other:\n    github: \"o/tool\"\n    asset: \"nope*\"\n")
	if _, _, err := f.PlanErr(); err == nil || !strings.Contains(err.Error(), "no asset matching") {
		t.Fatalf("no match: %v", err)
	}
}

func TestTakeoverAndRestore(t *testing.T) {
	f := setup(t)
	raw := []byte("#!/bin/sh\necho new\n")
	u := f.gh.file("/files/tool", raw)
	bin := modtest.WriteFile(t, f.HomePath("bin/tool"), "old")
	f.Spec("downloads:\n  tool:\n    url: \"" + u + "\"\n    dest: \"~/bin/tool\"\n    mode: \"0700\"\n    sha256: \"" + sum(raw) + "\"\n    on_change: \"hash -r\"\n")
	if c := modtest.Change(t, f.Apply(), "downloads:tool"); c.Label != "take over" {
		t.Fatalf("takeover: %+v", c)
	}
	if read(t, bin) != string(raw) || read(t, bin+downloads.BackupSuffix) != "old" {
		t.Fatal("takeover did not keep the original")
	}
	if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	f.Spec("")
	if c := modtest.Change(t, f.Apply(), "downloads:tool"); c.Action != resource.Delete {
		t.Fatalf("remove: %+v", c)
	}
	if read(t, bin) != "old" {
		t.Fatal("original not restored")
	}
	var ran bool
	for _, c := range f.Fake.Calls {
		ran = ran || strings.Contains(c.String(), "hash -r")
	}
	if !ran {
		t.Fatalf("on_change not run on removal: %v", f.Fake.Calls)
	}
}

func TestDirectoryModeLinksAndRemoval(t *testing.T) {
	f := setup(t)
	v1 := zipOf(t, entry{name: "nvim/bin/nvim", body: "nvim 1"}, entry{name: "nvim/share/old.txt", body: "old"})
	v2 := zipOf(t, entry{name: "nvim/bin/nvim", body: "nvim 2"}, entry{name: "nvim/share/new.txt", body: "new"})
	f.gh.publish("v1", false, relAsset{name: "nvim-linux-x86_64.zip", data: v1, digest: true})
	f.gh.publish("v2", true, relAsset{name: "nvim-linux-x86_64.zip", data: v2, digest: true})
	spec := func(v string) {
		f.Spec("downloads:\n  nvim:\n    github: \"o/tool\"\n    version: \"" + v + "\"\n    dest: \"~/opt/nvim/\"\n    links:\n      \"~/.local/bin/nvim\": \"bin/nvim\"\n")
	}
	spec("v1")
	f.Apply()
	link := f.HomePath(".local/bin/nvim")
	if read(t, link) != "nvim 1" {
		t.Fatal("link does not reach the binary")
	}
	if st := f.Attrs("downloads:nvim"); st["file_count"] == nil || st["files"] != nil {
		t.Fatalf("state must hold a count, not the file list: %v", st)
	}
	spec("v2")
	f.Apply()
	if _, err := os.Stat(f.HomePath("opt/nvim/share/old.txt")); !os.IsNotExist(err) {
		t.Fatal("stale file from v1 left behind")
	}
	if read(t, f.HomePath("opt/nvim/share/new.txt")) != "new" || read(t, link) != "nvim 2" {
		t.Fatal("v2 not installed")
	}
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("re-plan:\n%s", s)
	}
	f.Spec("")
	f.Apply()
	for _, p := range []string{"opt", ".local"} {
		if _, err := os.Lstat(f.HomePath(p)); !os.IsNotExist(err) {
			t.Errorf("%s left behind after removal", p)
		}
	}
}

func TestDirectoryModeBlocksNonEmptyDest(t *testing.T) {
	f := setup(t)
	f.gh.publish("v1", true, relAsset{name: "fonts.zip", data: zipOf(t, entry{name: "a.ttf", body: "a"}, entry{name: "b.otf", body: "b"}), digest: true})
	modtest.WriteFile(t, f.HomePath("fonts/mine.ttf"), "mine")
	f.Spec("downloads:\n  fonts:\n    github: \"o/tool\"\n    asset: \"fonts.zip\"\n    extract: \"*.ttf\"\n    dest: \"~/fonts/\"\n")
	if c := modtest.Change(t, f.Plan(), "downloads:fonts"); !strings.Contains(c.Blocked, "already has files") {
		t.Fatalf("block: %+v", c)
	}
	f.Spec("downloads:\n  fonts:\n    github: \"o/tool\"\n    asset: \"fonts.zip\"\n    extract: \"*.ttf\"\n    dest: \"~/fonts/\"\n    force: true\n")
	f.Apply()
	if read(t, f.HomePath("fonts/a.ttf")) != "a" {
		t.Fatal("extract glob not installed")
	}
	if _, err := os.Stat(f.HomePath("fonts/b.otf")); !os.IsNotExist(err) {
		t.Fatal("file outside the extract glob installed")
	}
	f.Spec("")
	f.Apply()
	if read(t, f.HomePath("fonts/mine.ttf")) != "mine" {
		t.Fatal("removal touched a file msw did not install")
	}
}

func TestOfflineUsesCache(t *testing.T) {
	f := setup(t)
	raw := []byte("binary")
	u := f.gh.file("/files/raw-tool", raw)
	f.Spec("downloads:\n  raw-tool:\n    url: \"" + u + "\"\n")
	f.Apply()
	f.gh.srv.Close()
	f.Opts.Offline = true
	modtest.WriteFile(t, f.HomePath(".local/bin/raw-tool"), "broken")
	if c := modtest.Change(t, f.Apply(), "downloads:raw-tool"); c.Label != "repair" {
		t.Fatalf("offline repair: %+v", c)
	}
	if read(t, f.HomePath(".local/bin/raw-tool")) != "binary" {
		t.Fatal("repair from cache failed")
	}
	f.Spec("downloads:\n  tool:\n    github: \"o/tool\"\n")
	if _, _, err := f.PlanErr(); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("offline lookup: %v", err)
	}
}

func TestSystemDestUsesSudo(t *testing.T) {
	f := setup(t)
	raw := []byte("sys")
	u := f.gh.file("/files/systool", raw)
	f.Spec("downloads:\n  systool:\n    url: \"" + u + "\"\n    dest: \"/opt/msw-test-bin/systool\"\n")
	p := f.Plan()
	c := modtest.Change(t, p, "downloads:systool")
	if c.Desired.Attrs.String("scope") != "system" {
		t.Fatalf("scope: %v", c.Desired.Attrs)
	}
	if !f.mod.NeedsPrivilege(f.Last, c.Desired, nil) {
		t.Fatal("system dest must need privilege")
	}
	f.Apply()
	var installed bool
	for _, call := range f.Fake.Calls {
		if call.Sudo && strings.Contains(call.String(), "/opt/msw-test-bin/systool") {
			installed = true
		}
	}
	if !installed {
		t.Fatalf("no sudo write: %v", f.Fake.Calls)
	}
}

func TestDestMoveRestoresOldPlaceAndTakesOverNew(t *testing.T) {
	f := setup(t)
	raw := []byte("new")
	u := f.gh.file("/files/tool", raw)
	oldBin := modtest.WriteFile(t, f.HomePath("bin/tool"), "mine at bin")
	newBin := modtest.WriteFile(t, f.HomePath(".local/bin/tool"), "mine at local")
	entry := func(dest string) string {
		return "downloads:\n  tool:\n    url: \"" + u + "\"\n    dest: \"" + dest + "\"\n    sha256: \"" + sum(raw) + "\"\n"
	}
	f.Spec(entry("~/bin/tool"))
	f.Apply()
	f.Spec(entry("~/.local/bin/tool"))
	if c := modtest.Change(t, f.Apply(), "downloads:tool"); c.Label != "move" {
		t.Fatalf("move: %+v", c)
	}
	if read(t, oldBin) != "mine at bin" || read(t, newBin) != "new" || read(t, newBin+downloads.BackupSuffix) != "mine at local" {
		t.Fatal("a dest move must restore the old place and take over the new one")
	}
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("re-plan:\n%s", s)
	}
	f.Spec("")
	f.Apply()
	if read(t, newBin) != "mine at local" || read(t, oldBin) != "mine at bin" {
		t.Fatal("removal must restore each original in its own place")
	}
}

func TestExistingBackupBlocksTakeoverAndMissingBackupDoesNotFailRemoval(t *testing.T) {
	f := setup(t)
	raw := []byte("new")
	u := f.gh.file("/files/tool", raw)
	bin := modtest.WriteFile(t, f.HomePath("bin/tool"), "mine")
	modtest.WriteFile(t, bin+downloads.BackupSuffix, "older backup")
	f.Spec("downloads:\n  tool:\n    url: \"" + u + "\"\n    dest: \"~/bin/tool\"\n    sha256: \"" + sum(raw) + "\"\n")
	if p := f.Plan(); len(p.Blocked()) != 1 {
		t.Fatalf("an existing backup must block the take-over: %s", modtest.Summary(p))
	}
	if err := os.Remove(bin + downloads.BackupSuffix); err != nil {
		t.Fatal(err)
	}
	f.Apply()
	if err := os.Remove(bin + downloads.BackupSuffix); err != nil {
		t.Fatal(err)
	}
	f.Spec("")
	if _, err := f.ApplyErr(); err != nil {
		t.Fatalf("a missing backup must not fail the removal: %v", err)
	}
	if _, err := os.Lstat(bin); !os.IsNotExist(err) {
		t.Fatal("download not removed")
	}
	if len(f.State().Addresses()) != 0 {
		t.Fatal("the resource must be forgotten")
	}
}

func TestDirectoryModeKeepsArchiveSymlinks(t *testing.T) {
	f := setup(t)
	asset := tgz(t, entry{name: "node/bin/node", body: "node", mode: 0o755}, entry{name: "node/lib/cli.js", body: "cli"}, entry{name: "node/bin/npm", link: "../lib/cli.js"})
	f.gh.publish("v1", true, relAsset{name: "node-linux-x64.tar.gz", data: asset, digest: true})
	f.Spec("downloads:\n  node:\n    github: \"o/tool\"\n    dest: \"~/opt/node/\"\n    links:\n      \"~/.local/bin/npm\": \"bin/npm\"\n")
	f.Apply()
	npm := f.HomePath("opt/node/bin/npm")
	if t2, err := os.Readlink(npm); err != nil || t2 != "../lib/cli.js" {
		t.Fatalf("archive symlink not kept: %q %v", t2, err)
	}
	if read(t, f.HomePath(".local/bin/npm")) != "cli" {
		t.Fatal("link through the archive symlink does not resolve")
	}
	if s := modtest.Summary(f.Plan()); s != "" {
		t.Fatalf("re-plan:\n%s", s)
	}
	if err := os.Remove(npm); err != nil {
		t.Fatal(err)
	}
	if c := modtest.Change(t, f.Plan(), "downloads:node"); c.Label != "repair" {
		t.Fatalf("a removed archive symlink is drift: %+v", c)
	}
	f.Spec("")
	f.Apply()
	if _, err := os.Lstat(f.HomePath("opt")); !os.IsNotExist(err) {
		t.Fatal("directory left behind")
	}
}
