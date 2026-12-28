// Package keys fetches, parses, verifies and serializes OpenPGP public keys for package repositories.
package keys

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

// MaxSize is the largest key file Fetch accepts.
const MaxSize = 1 << 20

// Fetcher downloads key files; AllowHTTP permits plain http, for tests only.
type Fetcher struct {
	Client    *http.Client
	AllowHTTP bool
	// Limit is the largest body accepted; zero means MaxSize.
	Limit int64
}

// Fetch downloads a key file, refusing non-HTTPS URLs and redirects, non-2xx responses and bodies over the limit.
func (f Fetcher) Fetch(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("key url: invalid URL")
	}
	shown := u.Redacted()
	if err := f.checkScheme(u); err != nil {
		return nil, fmt.Errorf("key url %s: %w", shown, err)
	}
	c := http.DefaultClient
	if f.Client != nil {
		c = f.Client
	}
	cl := *c
	cl.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := f.checkScheme(req.URL); err != nil {
			return fmt.Errorf("redirect to %s: %w", req.URL.Redacted(), err)
		}
		if c.CheckRedirect != nil {
			return c.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch key: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("fetch key %s: %s", shown, resp.Status)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = MaxSize
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("fetch key %s: %w", shown, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("fetch key %s: larger than %d bytes", shown, limit)
	}
	return data, nil
}

func (f Fetcher) checkScheme(u *url.URL) error {
	if u.Scheme == "https" || (f.AllowHTTP && u.Scheme == "http") {
		return nil
	}
	return fmt.Errorf("scheme %q not allowed, use https", u.Scheme)
}

var armorBegin = []byte("-----BEGIN PGP ")

// Parse reads public keys from ASCII-armored blocks or a binary keyring, rejecting private key material.
func Parse(data []byte) (openpgp.EntityList, error) {
	var el openpgp.EntityList
	if bytes.Contains(data, armorBegin) {
		for _, block := range splitArmor(data) {
			b, err := armor.Decode(bytes.NewReader(block))
			if err != nil {
				return nil, fmt.Errorf("decode armor: %w", err)
			}
			if b.Type != openpgp.PublicKeyType {
				return nil, fmt.Errorf("expected %q, got %q", openpgp.PublicKeyType, b.Type)
			}
			keys, err := openpgp.ReadKeyRing(b.Body)
			if err != nil {
				return nil, fmt.Errorf("read keyring: %w", err)
			}
			el = append(el, keys...)
		}
	} else {
		keys, err := openpgp.ReadKeyRing(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("read keyring: %w", err)
		}
		el = keys
	}
	if len(el) == 0 {
		return nil, errors.New("no public keys found")
	}
	for _, e := range el {
		if e.PrivateKey != nil {
			return nil, errors.New("key data contains a private key")
		}
	}
	return el, nil
}

// splitArmor cuts data at each armor header so concatenated blocks are all read.
func splitArmor(data []byte) [][]byte {
	var blocks [][]byte
	for {
		i := bytes.Index(data, armorBegin)
		if i < 0 {
			return blocks
		}
		data = data[i:]
		next := bytes.Index(data[len(armorBegin):], armorBegin)
		if next < 0 {
			return append(blocks, data)
		}
		blocks = append(blocks, data[:len(armorBegin)+next])
		data = data[len(armorBegin)+next:]
	}
}

// Fingerprints returns the primary key fingerprints as uppercase hex.
func Fingerprints(el openpgp.EntityList) []string {
	out := make([]string, len(el))
	for i, e := range el {
		out[i] = strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
	}
	return out
}

// Verify checks that a primary key in el has the full v4 (40 hex) or v6 (64 hex) fingerprint want.
func Verify(el openpgp.EntityList, want string) error {
	w, err := normFingerprint(want)
	if err != nil {
		return err
	}
	got := Fingerprints(el)
	for _, fp := range got {
		if fp == w {
			return nil
		}
	}
	return fmt.Errorf("fingerprint %s not found; key has %s", w, strings.Join(got, ", "))
}

func normFingerprint(want string) (string, error) {
	w := strings.ToUpper(strings.Join(strings.Fields(want), ""))
	if _, err := hex.DecodeString(w); err != nil || (len(w) != 40 && len(w) != 64) {
		return "", fmt.Errorf("fingerprint %q must be 40 or 64 hex digits", want)
	}
	return w, nil
}

// Select returns the entities whose primary key has the fingerprint want.
func Select(el openpgp.EntityList, want string) (openpgp.EntityList, error) {
	w, err := normFingerprint(want)
	if err != nil {
		return nil, err
	}
	var out openpgp.EntityList
	for i, fp := range Fingerprints(el) {
		if fp == w {
			out = append(out, el[i])
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no key with fingerprint %s; found %s", w, strings.Join(Fingerprints(el), ", "))
	}
	return out, nil
}

// Dearmor returns el as a binary keyring, the format apt expects for Signed-By *.gpg files.
func Dearmor(el openpgp.EntityList) ([]byte, error) {
	if len(el) == 0 {
		return nil, errors.New("no keys")
	}
	var buf bytes.Buffer
	for _, e := range el {
		if err := e.Serialize(&buf); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// Armor returns el as an ASCII-armored public key block, as rpm --import accepts.
func Armor(el openpgp.EntityList) ([]byte, error) {
	bin, err := Dearmor(el)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(bin); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}
