//go:build nosopslib

package secrets

import (
	"context"
	"errors"
	"path/filepath"
)

func decryptData(format string, data []byte) ([]byte, error) {
	var c CLI
	return c.DecryptData(context.Background(), format, data)
}

// EncryptYAML encrypts a plaintext YAML document destined for opts.FilePath
// with "sops encrypt", using the .sops.yaml rule that matches FilePath.
//
// This build has no stable re-encryption: prev is ignored and every call
// encrypts all values with a new data key, as if Rotate were set. The sops
// CLI rejects a matching rule that also sets encrypted_regex or another
// selection option, since UnencryptedRegex is passed on the command line.
func EncryptYAML(plain, _ []byte, opts EncryptOptions) ([]byte, error) {
	if opts.FilePath == "" {
		return nil, errors.New("encrypt YAML: no destination file path")
	}
	path, err := filepath.Abs(opts.FilePath)
	if err != nil {
		return nil, err
	}
	c := CLI{Config: opts.ConfigPath}
	return c.output(context.Background(), path, plain,
		"encrypt", "--filename-override", path,
		"--input-type", FormatYAML, "--output-type", FormatYAML,
		"--unencrypted-regex", opts.regex())
}

// StableReencryption reports whether unchanged values keep their ciphertext on re-encryption.
const StableReencryption = false
