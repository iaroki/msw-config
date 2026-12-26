package secrets

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestLoadOrCreateHMACKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "msw")
	path := filepath.Join(dir, "hmac.key")
	k1, err := LoadOrCreateHMACKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != HMACKeySize {
		t.Fatalf("key length %d", len(k1))
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v, want 0600", st.Mode().Perm())
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v, want 0700", st.Mode().Perm())
	}
	k2, err := LoadOrCreateHMACKey(path)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("second load: %x, %v; want %x", k2, err, k1)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateHMACKey(path); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("loose permissions not tightened: %v", st.Mode().Perm())
	}

	bad := writeFile(t, filepath.Join(t.TempDir(), "hmac.key"), "short")
	if _, err := LoadOrCreateHMACKey(bad); err == nil {
		t.Error("short key: want error")
	}
}

func TestHMAC(t *testing.T) {
	key := bytes.Repeat([]byte{1}, HMACKeySize)
	h := HMAC(key, []byte("content"))
	if !regexp.MustCompile(`^hmac-sha256:[0-9a-f]{64}$`).MatchString(h) {
		t.Fatalf("HMAC format: %s", h)
	}
	if h != HMAC(key, []byte("content")) {
		t.Error("HMAC not deterministic")
	}
	if h == HMAC(bytes.Repeat([]byte{2}, HMACKeySize), []byte("content")) {
		t.Error("HMAC ignores the key")
	}
}
