package keys

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

func newEntity(t *testing.T, v6 bool) *openpgp.Entity {
	t.Helper()
	cfg := &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA}
	if v6 {
		cfg = &packet.Config{Algorithm: packet.PubKeyAlgoEd25519, V6Keys: true}
	}
	e, err := openpgp.NewEntity("Repo Signing", "", "repo@example.com", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func spaced(fp string) string {
	var parts []string
	for i := 0; i < len(fp); i += 4 {
		parts = append(parts, fp[i:i+4])
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func TestRoundTrip(t *testing.T) {
	for _, v6 := range []bool{false, true} {
		e := newEntity(t, v6)
		armored, err := Armor(openpgp.EntityList{e})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(armored, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) ||
			!bytes.HasSuffix(armored, []byte("-----END PGP PUBLIC KEY BLOCK-----\n")) {
			t.Fatalf("unexpected armor:\n%s", armored)
		}
		el, err := Parse(armored)
		if err != nil {
			t.Fatal(err)
		}
		fps := Fingerprints(el)
		wantLen := 40
		if v6 {
			wantLen = 64
		}
		if len(fps) != 1 || len(fps[0]) != wantLen || fps[0] != strings.ToUpper(fps[0]) {
			t.Fatalf("fingerprints %v; want one %d-digit uppercase fingerprint", fps, wantLen)
		}
		if err := Verify(el, fps[0]); err != nil {
			t.Fatal(err)
		}
		if err := Verify(el, spaced(fps[0])); err != nil {
			t.Fatal(err)
		}

		bin, err := Dearmor(el)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bin, []byte("-----BEGIN")) {
			t.Fatal("dearmored keyring should be binary")
		}
		fromBin, err := Parse(bin)
		if err != nil {
			t.Fatal(err)
		}
		if got := Fingerprints(fromBin); len(got) != 1 || got[0] != fps[0] {
			t.Fatalf("binary round trip fingerprints %v; want %s", got, fps[0])
		}
		orig, _ := Dearmor(openpgp.EntityList{e})
		if !bytes.Equal(bin, orig) {
			t.Fatal("dearmored keyring differs from the original public key")
		}
	}
}

func TestVerifyErrors(t *testing.T) {
	el := openpgp.EntityList{newEntity(t, false)}
	fp := Fingerprints(el)[0]
	err := Verify(el, strings.Repeat("A", 40))
	if err == nil || !strings.Contains(err.Error(), fp) {
		t.Fatalf("want error listing %s, got %v", fp, err)
	}
	for _, bad := range []string{fp[24:], fp + "00", strings.Repeat("Z", 40), ""} {
		if err := Verify(el, bad); err == nil || !strings.Contains(err.Error(), "40 or 64 hex") {
			t.Errorf("Verify(%q) = %v; want format error", bad, err)
		}
	}
}

func TestParseMultipleBlocks(t *testing.T) {
	a, _ := Armor(openpgp.EntityList{newEntity(t, false)})
	b, _ := Armor(openpgp.EntityList{newEntity(t, true)})
	data := append(append([]byte("comment line\n"), a...), b...)
	el, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(el) != 2 {
		t.Fatalf("got %d keys; want 2", len(el))
	}
	if err := Verify(el, Fingerprints(el)[1]); err != nil {
		t.Fatal(err)
	}
}

func TestParseRejects(t *testing.T) {
	e := newEntity(t, false)
	var priv bytes.Buffer
	if err := e.SerializePrivate(&priv, nil); err != nil {
		t.Fatal(err)
	}
	var privArmor bytes.Buffer
	w, _ := armor.Encode(&privArmor, openpgp.PrivateKeyType, nil)
	w.Write(priv.Bytes())
	w.Close()

	cases := map[string][]byte{
		"empty":          nil,
		"garbage":        []byte("not a key"),
		"bad armor":      []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\n\n!!!\n-----END PGP PUBLIC KEY BLOCK-----\n"),
		"private armor":  privArmor.Bytes(),
		"private binary": priv.Bytes(),
	}
	for name, data := range cases {
		if _, err := Parse(data); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestFetch(t *testing.T) {
	key, _ := Armor(openpgp.EntityList{newEntity(t, false)})
	mux := http.NewServeMux()
	mux.HandleFunc("/key", func(w http.ResponseWriter, _ *http.Request) { w.Write(key) })
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) { w.Write(make([]byte, MaxSize+1)) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx := context.Background()
	f := Fetcher{Client: srv.Client(), AllowHTTP: true}

	got, err := f.Fetch(ctx, srv.URL+"/key")
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Fetch = %d bytes, %v", len(got), err)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want 404 error, got %v", err)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/big"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want size error, got %v", err)
	}
	for _, u := range []string{srv.URL + "/key", "ftp://example.com/key", "file:///etc/passwd"} {
		if _, err := (Fetcher{Client: srv.Client()}).Fetch(ctx, u); err == nil || !strings.Contains(err.Error(), "use https") {
			t.Errorf("Fetch(%s) = %v; want https error", u, err)
		}
	}
}

func TestFetchHTTPS(t *testing.T) {
	key, _ := Armor(openpgp.EntityList{newEntity(t, false)})
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(key) }))
	defer plain.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/key", func(w http.ResponseWriter, _ *http.Request) { w.Write(key) })
	mux.HandleFunc("/downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/key", http.StatusFound)
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	ctx := context.Background()

	f := Fetcher{Client: srv.Client()}
	got, err := f.Fetch(ctx, srv.URL+"/key")
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Fetch = %d bytes, %v", len(got), err)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/downgrade"); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("want redirect error, got %v", err)
	}
}

func TestFetchErrorsHidePassword(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	ctx := context.Background()
	const pass = "s3cretPassw0rd"
	withAuth := strings.Replace(srv.URL, "://", "://user:"+pass+"@", 1)
	for _, u := range []string{withAuth + "/missing", strings.Replace(withAuth, "http:", "ftp:", 1) + "/key", "https://user:" + pass + "@127.0.0.1:1/key", "https://user:" + pass + "@bad host/key"} {
		_, err := (Fetcher{Client: srv.Client(), AllowHTTP: true}).Fetch(ctx, u)
		if err == nil || strings.Contains(err.Error(), pass) {
			t.Errorf("Fetch(%s) = %v; want an error without the password", u, err)
		}
	}
}
