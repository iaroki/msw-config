package secrets

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// HMACKeySize is the length of the per-machine HMAC key in bytes.
const HMACKeySize = 32

// HMACPrefix marks HMAC values recorded in state.
const HMACPrefix = "hmac-sha256:"

// LoadOrCreateHMACKey reads the per-machine HMAC key, creating it (0600, in a 0700 dir) when missing.
func LoadOrCreateHMACKey(path string) ([]byte, error) {
	key, err := readHMACKey(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key = make([]byte, HMACKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hmac.key.*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(key); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	// Link fails if another process created the key first; that key wins.
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readHMACKey(path)
		}
		return nil, err
	}
	return key, nil
}

func readHMACKey(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			return nil, fmt.Errorf("%s: tighten permissions: %w", path, err)
		}
	}
	key, err := io.ReadAll(io.LimitReader(f, HMACKeySize+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(key) != HMACKeySize {
		return nil, fmt.Errorf("%s: invalid HMAC key (want %d bytes); delete it to create a new one", path, HMACKeySize)
	}
	return key, nil
}

// HMAC returns "hmac-sha256:<hex>" of data keyed with key.
func HMAC(key, data []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return HMACPrefix + hex.EncodeToString(m.Sum(nil))
}
