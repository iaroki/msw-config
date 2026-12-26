package secrets

import (
	"fmt"
	"os"

	"msw/internal/spec"
)

const ageKeyFileEnv = "SOPS_AGE_KEY_FILE"

// Decryptor decrypts SOPS files in memory and implements spec.Decryptor.
// Keys are found the way sops finds them: SOPS_AGE_KEY, SOPS_AGE_KEY_FILE,
// SOPS_AGE_KEY_CMD, SOPS_AGE_SSH_PRIVATE_KEY_FILE and _CMD, ~/.ssh/id_ed25519
// and id_rsa, then <user config dir>/sops/age/keys.txt.
type Decryptor struct {
	// Enabled false makes every decryption fail with an error matching spec.ErrNoKey.
	Enabled bool
	// IdentityFile, when set, is exported as SOPS_AGE_KEY_FILE for the rest of the
	// process (also seen by child sops processes); the old value is not restored.
	IdentityFile string
}

// NewDecryptor returns an enabled Decryptor using identityFile when it is not empty.
func NewDecryptor(identityFile string) *Decryptor {
	return &Decryptor{Enabled: true, IdentityFile: identityFile}
}

// Decrypt decrypts a SOPS file whose store format follows from its name
// (see FormatForPath) and returns the plaintext in the same format.
func (d *Decryptor) Decrypt(path string, data []byte) ([]byte, error) {
	return d.decrypt(FormatForPath(path), data)
}

func (d *Decryptor) decrypt(format string, data []byte) ([]byte, error) {
	if d == nil || !d.Enabled {
		return nil, fmt.Errorf("%w: SOPS decryption is disabled (secrets.enabled: false)", spec.ErrNoKey)
	}
	if d.IdentityFile != "" {
		if err := os.Setenv(ageKeyFileEnv, spec.ExpandHome(d.IdentityFile)); err != nil {
			return nil, err
		}
	}
	return decryptData(format, data)
}

// DecryptFile decrypts a SOPS file source and returns it in its original format.
func DecryptFile(d *Decryptor, path string, data []byte) ([]byte, error) {
	return d.Decrypt(path, data)
}

// DecryptYAML decrypts a SOPS YAML document whatever its file name.
func DecryptYAML(d *Decryptor, _ string, data []byte) ([]byte, error) {
	return d.decrypt(FormatYAML, data)
}

// DefaultUnencryptedRegex keeps the state header readable before decryption.
const DefaultUnencryptedRegex = "^(kind|version|lineage|serial)$"

// EncryptOptions controls EncryptYAML.
type EncryptOptions struct {
	// FilePath is the destination; it selects the .sops.yaml creation rule.
	FilePath string
	// ConfigPath is the .sops.yaml to use; empty searches upward from FilePath like sops.
	ConfigPath string
	// UnencryptedRegex selects keys left in plaintext; empty means DefaultUnencryptedRegex.
	// sops matches it against every key on a value's path, not just top-level keys.
	UnencryptedRegex string
	// Rotate forces a new data key and recipients from .sops.yaml.
	Rotate bool
}

func (o EncryptOptions) regex() string {
	if o.UnencryptedRegex == "" {
		return DefaultUnencryptedRegex
	}
	return o.UnencryptedRegex
}
