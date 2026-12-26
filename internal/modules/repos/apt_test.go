package repos

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/keys"
	"msw/internal/resource"
	"msw/internal/spec"
)

const (
	hcSources = "/etc/apt/sources.list.d/msw-hashicorp.sources"
	hcKeyring = "/etc/apt/keyrings/msw-hashicorp.gpg"
)

func spaced(fp string) string {
	var parts []string
	for i := 0; i < len(fp); i += 4 {
		parts = append(parts, fp[i:i+4])
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func TestAptStructured(t *testing.T) {
	h := newHarness(t, debian)
	key, fp := newKey(t)
	srv := keyServer(t, map[string][]byte{"/gpg": key})
	repo := spec.AptRepo{URIs: "https://apt.releases.hashicorp.com", Suites: "trixie", Components: "main", Architectures: "amd64", KeyURL: srv.URL + "/gpg", KeyFingerprint: spaced(fp)}
	h.spec.Repos.Apt = map[string]spec.AptRepo{"hashicorp": repo}

	cs := h.apply()
	if got := summary(cs); got != "create repos.apt:hashicorp [create: deb822 source + keyring]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), installRe("0644", h.root, hcKeyring), installRe("0644", h.root, hcSources))
	want := "Types: deb\nURIs: https://apt.releases.hashicorp.com\nSuites: trixie\nComponents: main\nArchitectures: amd64\nSigned-By: /etc/apt/keyrings/msw-hashicorp.gpg\n"
	if got := h.read(hcSources); got != want {
		t.Fatalf("sources:\n%s", got)
	}
	ring := []byte(h.read(hcKeyring))
	if bytes.Contains(ring, []byte("BEGIN PGP")) {
		t.Fatal("keyring is armored")
	}
	el, err := keys.Parse(ring)
	if err != nil || keys.Verify(el, fp) != nil {
		t.Fatalf("keyring: %v", err)
	}
	st := h.state[resource.Addr(Apt, "hashicorp")]
	if st.String("file") != hcSources || st.String("keyring") != hcKeyring || st.String("key_fingerprint") != fp || st.String("sha256") != sha256Hex([]byte(want)) {
		t.Fatalf("state: %v", st)
	}
	if h.rt.Shared(SharedChanged) != true {
		t.Fatal("repos.changed not set")
	}
	tmp := strings.Fields(h.fake.Mutations()[0])[9]
	if _, err := os.Stat(filepath.Dir(tmp)); !os.IsNotExist(err) {
		t.Fatalf("temp dir left behind: %s", tmp)
	}

	h.noChanges()
	if h.rt.Shared(SharedChanged) != nil {
		t.Fatal("no-op plan set repos.changed")
	}

	repo.Components = "main contrib"
	h.spec.Repos.Apt["hashicorp"] = repo
	cs = h.apply()
	if got := summary(cs); got != "update repos.apt:hashicorp [update: source changed]" {
		t.Fatalf("update plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), installRe("0644", h.root, hcSources))
	if !strings.Contains(h.read(hcSources), "Components: main contrib\n") {
		t.Fatal("source not updated")
	}

	// Local edits are drift and converge back.
	if err := os.WriteFile(filepath.Join(h.root, hcSources), []byte("Types: deb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cs = h.plan()
	if c := pending(cs); len(c) != 1 || !c[0].Drift {
		t.Fatalf("drift: %s", summary(cs))
	}

	h.spec.Repos.Apt = nil
	cs = h.apply()
	if got := summary(cs); got != "delete repos.apt:hashicorp [delete: deb822 source + keyring]" {
		t.Fatalf("delete plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), "sudo rm -f "+filepath.Join(h.root, hcSources)+" "+filepath.Join(h.root, hcKeyring))
	if h.exists(hcSources) || h.exists(hcKeyring) || len(h.state) != 0 {
		t.Fatalf("not removed: state %v", h.state)
	}
	if h.rt.Shared(SharedChanged) != true {
		t.Fatal("repos.changed not set on delete")
	}
	h.noChanges()
}

func TestAptKeyDroppedRemovesKeyring(t *testing.T) {
	h := newHarness(t, debian)
	key, fp := newKey(t)
	repo := spec.AptRepo{URIs: "https://repo.example.org/debian", Suites: "trixie", Key: string(key), KeyFingerprint: fp}
	h.spec.Repos.Apt = map[string]spec.AptRepo{"ex": repo}
	h.apply()
	repo.Key, repo.KeyFingerprint = "", ""
	h.spec.Repos.Apt["ex"] = repo
	cs := h.apply()
	if got := summary(cs); got != "update repos.apt:ex [update: source, keyring changed]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), installRe("0644", h.root, "/etc/apt/sources.list.d/msw-ex.sources"), "sudo rm -f "+filepath.Join(h.root, "/etc/apt/keyrings/msw-ex.gpg"))
	if strings.Contains(h.read("/etc/apt/sources.list.d/msw-ex.sources"), "Signed-By") {
		t.Fatal("Signed-By kept")
	}
	h.noChanges()
}

func TestAptKeyURLUnreachableKeepsVerifiedKeyring(t *testing.T) {
	h := newHarness(t, debian)
	key, fp := newKey(t)
	srv := keyServer(t, map[string][]byte{"/gpg": key})
	h.spec.Repos.Apt = map[string]spec.AptRepo{"hashicorp": {URIs: "https://apt.releases.hashicorp.com", Suites: "trixie", KeyURL: srv.URL + "/gpg", KeyFingerprint: fp}}
	h.apply()
	srv.Close()
	h.noChanges()
	if n := h.rt.Notices(); len(n) != 1 || !strings.Contains(n[0], "kept the current keyring") {
		t.Fatalf("notices: %v", n)
	}
	h.state = map[resource.Address]resource.Attrs{}
	if err := os.Remove(filepath.Join(h.root, hcKeyring)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.tryPlan(); err == nil {
		t.Fatal("unreachable key_url without a live keyring planned")
	}
}

func TestAptWrongFingerprint(t *testing.T) {
	h := newHarness(t, debian)
	key, _ := newKey(t)
	_, other := newKey(t)
	srv := keyServer(t, map[string][]byte{"/gpg": key})
	h.spec.Repos.Apt = map[string]spec.AptRepo{"hashicorp": {URIs: "https://apt.releases.hashicorp.com", Suites: "trixie", KeyURL: srv.URL + "/gpg", KeyFingerprint: other}}
	_, _, err := h.tryPlan()
	if err == nil || !strings.Contains(err.Error(), "fingerprint "+other+" not found") {
		t.Fatalf("err: %v", err)
	}
	if m := h.fake.Mutations(); len(m) > 0 {
		t.Fatalf("mutations: %v", m)
	}
	h.spec.Repos.Apt = map[string]spec.AptRepo{"hashicorp": {URIs: "https://apt.releases.hashicorp.com", Suites: "trixie", Key: string(key), KeyFingerprint: "ABCD"}}
	if _, _, err := h.tryPlan(); err == nil || !strings.Contains(err.Error(), "40 or 64 hex digits") {
		t.Fatalf("short fingerprint: %v", err)
	}
}

func TestAptInlineSource(t *testing.T) {
	h := newHarness(t, debian)
	key, fp := newKey(t)
	corp := "Types: deb\nURIs: https://repo.example.corp/debian\nSuites: trixie\nComponents: main\n"
	plain := "# vendor repo\nTypes: deb\nURIs: https://deb.example.org\nSuites: stable\nComponents: main\n"
	h.spec.Repos.Apt = map[string]spec.AptRepo{
		"corp":  {Source: corp, Key: string(key), KeyFingerprint: fp},
		"plain": {Source: plain},
	}
	cs := h.apply()
	if got := summary(cs); got != "create repos.apt:corp [create: deb822 source + keyring]; create repos.apt:plain [create: deb822 source]" {
		t.Fatalf("plan: %s", got)
	}
	if got := h.read("/etc/apt/sources.list.d/msw-corp.sources"); got != corp+"Signed-By: /etc/apt/keyrings/msw-corp.gpg\n" {
		t.Fatalf("corp:\n%s", got)
	}
	if got := h.read("/etc/apt/sources.list.d/msw-plain.sources"); got != plain {
		t.Fatalf("plain:\n%s", got)
	}
	if h.exists("/etc/apt/keyrings/msw-plain.gpg") {
		t.Fatal("keyring without a key")
	}
	h.noChanges()

	h.spec.Repos.Apt = map[string]spec.AptRepo{"bad": {Source: "deb [arch=amd64] https://deb.example.org stable main\n"}}
	if _, _, err := h.tryPlan(); err == nil || !strings.Contains(err.Error(), "deb822") {
		t.Fatalf("one-line source: %v", err)
	}
}

func TestInlineDeb822SignedBy(t *testing.T) {
	src := "Types: deb\nURIs: https://a.example\nSuites: x\n\nTypes: deb-src\nURIs: https://b.example\nSuites: y\nSigned-By: /usr/share/keyrings/b.gpg\n\nTypes: deb\nURIs: https://c.example\nSuites: z"
	got, uri, err := inlineDeb822(src, "/etc/apt/keyrings/msw-x.gpg")
	if err != nil {
		t.Fatal(err)
	}
	want := "Types: deb\nURIs: https://a.example\nSuites: x\nSigned-By: /etc/apt/keyrings/msw-x.gpg\n\nTypes: deb-src\nURIs: https://b.example\nSuites: y\nSigned-By: /usr/share/keyrings/b.gpg\n\nTypes: deb\nURIs: https://c.example\nSuites: z\nSigned-By: /etc/apt/keyrings/msw-x.gpg\n"
	if string(got) != want || uri != "https://a.example" {
		t.Fatalf("got %q (uri %q)", got, uri)
	}
}

func TestAptAuth(t *testing.T) {
	const pw = "s3cr3t-pw"
	const authPath = "/etc/apt/auth.conf.d/msw-corp.conf"
	h := newHarness(t, debian)
	repo := spec.AptRepo{URIs: "https://repo.example.corp:8443/debian", Suites: "trixie", Components: "main", Auth: &spec.RepoAuth{Login: "deploy", Password: pw}}
	h.spec.Repos.Apt = map[string]spec.AptRepo{"corp": repo}

	cs, ds, err := h.tryPlan()
	if err != nil {
		t.Fatal(err)
	}
	if !ds.Resources[0].Sensitive {
		t.Fatal("repo with auth not sensitive")
	}
	if len(h.sec.sensitive) != 1 || h.sec.sensitive[0] != pw {
		t.Fatalf("sensitive: %v", h.sec.sensitive)
	}
	noSecret(t, pw, cs)

	cs = h.apply()
	if got := summary(cs); got != "create repos.apt:corp [create: deb822 source + auth]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), installRe("0600", h.root, authPath), installRe("0644", h.root, "/etc/apt/sources.list.d/msw-corp.sources"))
	if got := h.read(authPath); got != "machine repo.example.corp:8443 login deploy password "+pw+"\n" {
		t.Fatalf("auth: %q", got)
	}
	if m := h.mode(authPath); m != 0o600 {
		t.Fatalf("auth mode %04o", m)
	}
	st := h.state[resource.Addr(Apt, "corp")]
	if !strings.HasPrefix(st.String("auth_hmac"), "hmac-sha256:") || st.String("auth") != authPath {
		t.Fatalf("state: %v", st)
	}
	noSecret(t, pw, cs, st, h.fake.Commands())
	h.noChanges()

	// A root-owned 0600 file is unreadable to the planner: it compares size and the recorded HMAC.
	h.unreadable = filepath.Join(h.root, authPath)
	h.noChanges()

	repo.Auth = &spec.RepoAuth{Login: "deploy", Password: "n3w-s3cr3"}
	h.spec.Repos.Apt["corp"] = repo
	cs = h.apply()
	if got := summary(cs); got != "update repos.apt:corp [update: auth changed]" {
		t.Fatalf("update plan: %s", got)
	}
	if d := pending(cs)[0].Diff; len(d) != 1 || !d[0].Sensitive || d[0].Old != "(sensitive)" || d[0].New != "(sensitive)" {
		t.Fatalf("diff: %+v", d)
	}
	noSecret(t, "n3w-s3cr3", cs, h.state, h.fake.Commands())
	if got := h.read(authPath); !strings.Contains(got, "n3w-s3cr3") {
		t.Fatalf("auth not rewritten: %q", got)
	}
	h.noChanges()

	// Without an HMAC key an unreadable sensitive file can only be compared by size.
	h.sec = nil
	repo.Auth = &spec.RepoAuth{Login: "deploy", Password: "same-size"}
	h.spec.Repos.Apt["corp"] = repo
	h.noChanges()
	repo.Auth = &spec.RepoAuth{Login: "deploy", Password: "longer-secret"}
	h.spec.Repos.Apt["corp"] = repo
	if got := summary(h.plan()); got != "update repos.apt:corp [update: auth changed]" {
		t.Fatalf("size change: %s", got)
	}
	h.unreadable = ""

	h.spec.Repos.Apt = nil
	h.apply()
	if h.exists(authPath) {
		t.Fatal("auth file left behind")
	}
}

func TestAptAuthRejectsWhitespace(t *testing.T) {
	h := newHarness(t, debian)
	h.spec.Repos.Apt = map[string]spec.AptRepo{"corp": {URIs: "https://repo.example.corp", Suites: "trixie", Auth: &spec.RepoAuth{Login: "u", Password: "a b"}}}
	_, _, err := h.tryPlan()
	if err == nil || strings.Contains(err.Error(), "a b") {
		t.Fatalf("err: %v", err)
	}
}

func noSecret(t *testing.T, secret string, vs ...any) {
	t.Helper()
	for _, v := range vs {
		var s string
		switch v := v.(type) {
		case []*resource.Change:
			for _, c := range v {
				s += fmt.Sprintf("%s %s %s %v %+v %v %v\n", c.Label, c.Detail, c.Reason, c.Notes, c.Diff, c.NewState, c.State)
				if c.Desired != nil {
					s += fmt.Sprint(c.Desired.Attrs)
				}
			}
		default:
			s = fmt.Sprintf("%+v", v)
		}
		if strings.Contains(s, secret) {
			t.Fatalf("secret leaked: %s", s)
		}
	}
}
