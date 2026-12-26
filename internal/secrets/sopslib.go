//go:build !nosopslib

package secrets

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/getsops/sops/v3"
	"github.com/getsops/sops/v3/aes"
	"github.com/getsops/sops/v3/cmd/sops/common"
	"github.com/getsops/sops/v3/cmd/sops/formats"
	"github.com/getsops/sops/v3/config"
	"github.com/getsops/sops/v3/keyservice"
	sopsyaml "github.com/getsops/sops/v3/stores/yaml"
	"github.com/getsops/sops/v3/version"
)

// decryptData mirrors decrypt.DataWithFormat, but reports a data key that no
// available key can decrypt as a keyError.
func decryptData(format string, data []byte) ([]byte, error) {
	store := common.StoreForFormat(formats.FormatFromString(format), config.NewStoresConfig())
	tree, _, err := openTree(store, data, aes.NewCipher())
	if err != nil {
		return nil, err
	}
	return store.EmitPlainFile(tree.Branches)
}

// openTree loads and decrypts a SOPS document in place and verifies its MAC.
func openTree(store sops.Store, data []byte, cipher sops.Cipher) (sops.Tree, []byte, error) {
	tree, err := store.LoadEncryptedFile(data)
	if err != nil {
		return tree, nil, err
	}
	key, err := dataKey(&tree.Metadata)
	if err != nil {
		return tree, nil, err
	}
	mac, err := tree.Decrypt(key, cipher)
	if err != nil {
		return tree, nil, err
	}
	stored, err := aes.NewCipher().Decrypt(tree.Metadata.MessageAuthenticationCode, key, tree.Metadata.LastModified.Format(time.RFC3339))
	if err != nil {
		return tree, nil, fmt.Errorf("cannot decrypt the MAC: %w", err)
	}
	if stored != mac {
		return tree, nil, errors.New("MAC mismatch: the file was changed without sops")
	}
	return tree, key, nil
}

// dataKeys caches unwrapped data keys by their wrapped form, so reading a
// state file and re-encrypting it in the same run unwraps the key (and asks a
// YubiKey for a touch) once. age ciphertext binds the wrapped blob to one key.
var dataKeys sync.Map

func dataKey(md *sops.Metadata) ([]byte, error) {
	h := sha256.New()
	for _, g := range md.KeyGroups {
		for _, k := range g {
			fmt.Fprintf(h, "%s\x00%s\x00%s\x00", k.TypeToIdentifier(), k.ToString(), k.EncryptedDataKey())
		}
		h.Write([]byte{0xff})
	}
	id := string(h.Sum(nil))
	if k, ok := dataKeys.Load(id); ok {
		md.DataKey = k.([]byte)
		return md.DataKey, nil
	}
	if err := unsetBlankKeyCommands(); err != nil {
		return nil, err
	}
	key, err := md.GetDataKeyWithKeyServices([]keyservice.KeyServiceClient{keyservice.NewLocalClient()}, sops.DefaultDecryptionOrder)
	if err != nil {
		return nil, newKeyError(err)
	}
	dataKeys.Store(id, key)
	return key, nil
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func newKeyError(err error) error {
	msg := err.Error()
	if ue, ok := errors.AsType[sops.UserError](err); ok {
		msg = ue.UserError()
	}
	return &keyError{msg: strings.TrimSpace(ansiEscape.ReplaceAllString(msg, "")), err: err}
}

// EncryptYAML encrypts a plaintext YAML document destined for opts.FilePath.
//
// If prev is a SOPS file that decrypts with the available keys and Rotate is
// false, prev's data key and recipients are kept, and every value whose key
// path and plaintext are unchanged keeps prev's exact ENC[...] string; only
// changed values get new ciphertext, with sops' own random IV. The MAC and
// lastmodified are recomputed. An unchanged plaintext returns prev as is.
//
// Otherwise a new data key is generated for the recipients of the .sops.yaml
// creation rule matching FilePath. Only UnencryptedRegex decides which values
// stay plaintext: the rule's encrypted_regex, suffixes, comment regexes and
// mac_only_encrypted are ignored.
//
// Comments are dropped: sops would store them as "#ENC[...]" lines, which
// yamllint's comments rule rejects and a "# " restyle would break.
func EncryptYAML(plain, prev []byte, opts EncryptOptions) ([]byte, error) {
	if opts.FilePath == "" {
		return nil, errors.New("encrypt YAML: no destination file path")
	}
	path, err := filepath.Abs(opts.FilePath)
	if err != nil {
		return nil, err
	}
	re := opts.regex()
	if _, err := regexp.Compile(re); err != nil {
		return nil, fmt.Errorf("unencrypted regex %q: %w", re, err)
	}
	store := sopsyaml.NewStore(&config.NewStoresConfig().YAML)
	branches, err := store.LoadPlainFile(plain)
	if err != nil {
		return nil, err
	}
	if len(branches) == 0 {
		return nil, errors.New("encrypt YAML: empty document")
	}
	if store.HasSopsTopLevelKey(branches[0]) {
		return nil, errors.New("encrypt YAML: the plaintext already has a top-level sops key")
	}
	for i, b := range branches {
		branches[i] = stripComments(b).(sops.TreeBranch)
	}
	if !opts.Rotate && bytes.Contains(prev, []byte("sops")) && isSopsYAML(path, prev) {
		if out, ok, err := reencrypt(store, branches, prev, path, re); ok {
			return out, err
		}
	}
	return encryptNew(store, branches, path, opts.ConfigPath, re)
}

// reencrypt reports ok=false when prev cannot be opened, so the caller encrypts afresh.
func reencrypt(store *sopsyaml.Store, branches sops.TreeBranches, prev []byte, path, re string) ([]byte, bool, error) {
	rec := &recordingCipher{Cipher: aes.NewCipher(), seen: map[leafKey][]string{}}
	old, key, err := openTree(store, prev, rec)
	if err != nil {
		return nil, false, nil
	}
	md := withSelection(old.Metadata, re)
	if sameSelection(md, old.Metadata) && branchesEqual(old.Branches, branches) {
		return prev, true, nil
	}
	if newer, err := version.AIsNewerThanB(version.Version, md.Version); err == nil && newer {
		md.Version = version.Version
	}
	tree := sops.Tree{Branches: branches, Metadata: md, FilePath: path}
	cipher := &reusingCipher{Cipher: aes.NewCipher(), prev: rec.seen}
	if err := common.EncryptTree(common.EncryptTreeOpts{Tree: &tree, Cipher: cipher, DataKey: key}); err != nil {
		return nil, true, err
	}
	out, err := store.EmitEncryptedFile(tree)
	return out, true, err
}

func encryptNew(store *sopsyaml.Store, branches sops.TreeBranches, path, confPath, re string) ([]byte, error) {
	if confPath == "" {
		res, err := config.LookupConfigFile(path)
		if err != nil {
			return nil, fmt.Errorf("no .sops.yaml found for %s", path)
		}
		confPath = res.Path
	}
	rule, err := config.LoadCreationRuleForFile(confPath, path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", confPath, err)
	}
	if rule == nil || len(rule.KeyGroups) == 0 {
		return nil, fmt.Errorf("%s: no creation rule with keys matches %s", confPath, path)
	}
	md := withSelection(sops.Metadata{
		KeyGroups:       rule.KeyGroups,
		ShamirThreshold: rule.ShamirThreshold,
		Version:         version.Version,
	}, re)
	tree := sops.Tree{Branches: branches, Metadata: md, FilePath: path}
	key, errs := tree.GenerateDataKeyWithKeyServices([]keyservice.KeyServiceClient{keyservice.NewLocalClient()})
	if len(errs) > 0 {
		return nil, fmt.Errorf("generate data key: %w", errors.Join(errs...))
	}
	if err := common.EncryptTree(common.EncryptTreeOpts{Tree: &tree, Cipher: aes.NewCipher(), DataKey: key}); err != nil {
		return nil, err
	}
	return store.EmitEncryptedFile(tree)
}

func withSelection(md sops.Metadata, re string) sops.Metadata {
	md.UnencryptedSuffix, md.EncryptedSuffix = "", ""
	md.EncryptedRegex, md.UnencryptedCommentRegex, md.EncryptedCommentRegex = "", "", ""
	md.UnencryptedRegex, md.MACOnlyEncrypted = re, false
	return md
}

func sameSelection(a, b sops.Metadata) bool {
	return a.UnencryptedSuffix == b.UnencryptedSuffix && a.EncryptedSuffix == b.EncryptedSuffix &&
		a.UnencryptedRegex == b.UnencryptedRegex && a.EncryptedRegex == b.EncryptedRegex &&
		a.UnencryptedCommentRegex == b.UnencryptedCommentRegex && a.EncryptedCommentRegex == b.EncryptedCommentRegex &&
		a.MACOnlyEncrypted == b.MACOnlyEncrypted
}

func branchesEqual(a, b sops.TreeBranches) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equals(b[i]) {
			return false
		}
	}
	return true
}

func stripComments(v any) any {
	switch v := v.(type) {
	case sops.TreeBranch:
		out := v[:0]
		for _, it := range v {
			if _, ok := it.Key.(sops.Comment); !ok {
				it.Value = stripComments(it.Value)
				out = append(out, it)
			}
		}
		return out
	case []any:
		out := v[:0]
		for _, it := range v {
			if _, ok := it.(sops.Comment); !ok {
				out = append(out, stripComments(it))
			}
		}
		return out
	}
	return v
}

// leafKey identifies a value by its additional data (the key path) and typed plaintext.
type leafKey struct{ aad, typ, val string }

func leafKeyOf(v any, aad string) (leafKey, bool) {
	b, err := sops.ToBytes(v)
	if err != nil {
		return leafKey{}, false
	}
	return leafKey{aad: aad, typ: fmt.Sprintf("%T", v), val: string(b)}, true
}

// recordingCipher remembers the ciphertext of every value it decrypts.
type recordingCipher struct {
	aes.Cipher
	seen map[leafKey][]string
}

func (c *recordingCipher) Decrypt(ciphertext string, key []byte, aad string) (any, error) {
	v, err := c.Cipher.Decrypt(ciphertext, key, aad)
	if err == nil && ciphertext != "" {
		if k, ok := leafKeyOf(v, aad); ok {
			c.seen[k] = append(c.seen[k], ciphertext)
		}
	}
	return v, err
}

// reusingCipher returns the recorded ciphertext for a value that is unchanged
// under the same data key, in document order, and encrypts anything else anew.
type reusingCipher struct {
	aes.Cipher
	prev map[leafKey][]string
}

func (c *reusingCipher) Encrypt(v any, key []byte, aad string) (string, error) {
	if k, ok := leafKeyOf(v, aad); ok {
		if q := c.prev[k]; len(q) > 0 {
			c.prev[k] = q[1:]
			return q[0], nil
		}
	}
	return c.Cipher.Encrypt(v, key, aad)
}

// StableReencryption reports whether unchanged values keep their ciphertext on re-encryption.
const StableReencryption = true

func unsetBlankKeyCommands() error {
	for _, k := range keyCommands {
		if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) == "" {
			if err := os.Unsetenv(k); err != nil {
				return err
			}
		}
	}
	return nil
}
