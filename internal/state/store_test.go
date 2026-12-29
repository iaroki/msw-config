package state

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/resource"
	"msw/internal/ytree"
)

var t0 = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func TestLockFailsFastAndReleases(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "x.state.yaml")
	a, b := &Store{Path: path}, &Store{Path: path}
	if err := a.Lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // 5s
	defer cancel()
	start := time.Now()
	if err := b.Lock(ctx); err == nil || !strings.Contains(err.Error(), "another msw run holds the lock") {
		t.Fatalf("second lock: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("lock waited instead of failing fast")
	}
	a.Unlock()
	a.Unlock()
	if err := b.Lock(context.Background()); err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	b.Unlock()
}

// fakeCodec stands in for SOPS: the payload is hex, and a sops: map marks the file encrypted.
type fakeCodec struct {
	prevs [][]byte
	fail  bool
}

func (c *fakeCodec) Encrypt(plain, prev []byte, _ string) ([]byte, error) {
	if c.fail {
		return nil, errors.New("no recipients")
	}
	c.prevs = append(c.prevs, prev)
	return fmt.Appendf(nil, "---\nkind: \"state\"\npayload: %q\nsops:\n  mac: \"m\"\n", hex.EncodeToString(plain)), nil
}

func (c *fakeCodec) Decrypt(data []byte, _ string) ([]byte, error) {
	t, err := ytree.Parse("state", data)
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(t.Get("payload").Value)
}

func TestSaveFailureLeavesStateUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.state.yaml")
	codec := &fakeCodec{fail: true}
	s := &Store{Path: path, Encrypt: true, Codec: codec}
	st := New("x.yaml")
	st.Set(resource.Addr("pkg", "a"), resource.Attrs{"v": "1"})
	for range 2 {
		if err := s.Save(st, t0); err == nil {
			t.Fatal("save succeeded")
		}
	}
	if st.Serial != 0 || st.LastApply != "" || st.Exists() {
		t.Fatalf("failed saves moved the state: serial %d, last_apply %q", st.Serial, st.LastApply)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file written: %v", err)
	}
	codec.fail = false
	if err := s.Save(st, t0); err != nil {
		t.Fatal(err)
	}
	if st.Serial != 1 || !st.Exists() || codec.prevs[0] != nil {
		t.Fatalf("serial %d, prev %q", st.Serial, codec.prevs)
	}
	st.Set(resource.Addr("pkg", "b"), resource.Attrs{"v": "1"})
	if err := s.Save(st, t0); err != nil {
		t.Fatal(err)
	}
	if len(codec.prevs) != 2 || codec.prevs[1] == nil {
		t.Fatal("re-encryption did not get the previous ciphertext")
	}
	got, err := (&Store{Path: path, Codec: codec}).Load("x.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got.Serial != 2 || len(got.Addresses()) != 2 {
		t.Fatalf("decrypted state: serial %d, %v", got.Serial, got.Addresses())
	}
	if _, err := (&Store{Path: path}).Load("x.yaml"); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("load without a codec: %v", err)
	}
}

func TestBackupsRollPerStateFile(t *testing.T) {
	root, backups := t.TempDir(), t.TempDir()
	var stores []*Store
	var states []*State
	for _, d := range []string{"a", "b"} {
		stores = append(stores, &Store{Path: filepath.Join(root, d, "debian.state.yaml"), BackupDir: backups, Backups: 2})
		states = append(states, New("debian.yaml"))
	}
	for i := range 4 {
		for j, s := range stores {
			states[j].Set(resource.Addr("pkg", fmt.Sprint(i)), resource.Attrs{})
			if err := s.Save(states[j], t0); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, s := range stores {
		m, _ := filepath.Glob(filepath.Join(backups, "debian.state."+pathKey(s.Path)+".*.yaml"))
		if len(m) != 2 {
			t.Fatalf("%s: %d backups", s.Path, len(m))
		}
	}
}

func TestMoveBackups(t *testing.T) {
	root, backups := t.TempDir(), t.TempDir()
	from, to := filepath.Join(root, "www.state.yaml"), filepath.Join(root, "home.state.yaml")
	s, st := &Store{Path: from, BackupDir: backups, Backups: 5}, New("www.yaml")
	for i := range 3 {
		st.Set(resource.Addr("pkg", fmt.Sprint(i)), resource.Attrs{})
		if err := s.Save(st, t0); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := MoveBackups(backups, from, to); err != nil || n != 2 {
		t.Fatalf("moved %d: %v", n, err)
	}
	if m, _ := filepath.Glob(filepath.Join(backups, backupBase(to)+".*.yaml")); len(m) != 2 {
		t.Fatalf("%d backups under the new name", len(m))
	}
	if m, _ := filepath.Glob(filepath.Join(backups, backupBase(from)+".*.yaml")); len(m) != 0 {
		t.Fatalf("%d backups left under the old name", len(m))
	}
}

func TestParseVersions(t *testing.T) {
	for body, want := range map[string]string{
		"resources: {}\n":  "",
		"version: 1\n":     "",
		"version: \"x\"\n": "invalid state version",
		"version: 2\n":     "newer than this msw supports",
		"version: 0\n":     "no migration from state version 0",
		"version: 1\nresources:\n  pkg:\n    a:\n": "",
	} {
		st, err := Parse("x", []byte("---\nkind: \"state\"\n"+body))
		switch {
		case want == "" && err != nil:
			t.Errorf("%q: %v", body, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%q: %v, want %q", body, err, want)
		case want == "" && (st.Version != SupportedVersion || !strings.Contains(string(st.Marshal()), "\nversion: 1\n")):
			t.Errorf("%q: version %d", body, st.Version)
		}
	}
	if _, err := Parse("x", []byte("---\nkind: \"spec\"\n")); err == nil || !strings.Contains(err.Error(), "not a state file") {
		t.Fatalf("kind: %v", err)
	}
}

func TestStateEdges(t *testing.T) {
	var st State
	st.Set(resource.Addr("pkg", "a"), nil)
	if a, ok := st.Get(resource.Addr("pkg", "a")); !ok || a == nil {
		t.Fatal("set on a zero state")
	}
	st.Delete(resource.Addr("pkg", "a"))
	st.Delete(resource.Addr("svc", "x"))
	if len(st.Resources) != 0 {
		t.Fatalf("empty module kept: %v", st.Resources)
	}
	st.Set(resource.Addr("users", "u/group/g"), resource.Attrs{"previous": map[string]any{"groups": []any{"a", "b"}}, "small": map[string]any{"x": "1"}})
	out := string(st.Marshal())
	if !strings.Contains(out, "previous:\n        groups:\n          - \"a\"") || !strings.Contains(out, "small:\n        x: \"1\"") {
		t.Fatalf("block style:\n%s", out)
	}
}
