//go:build nosopslib

package secrets

import (
	"bytes"
	"os/exec"
	"testing"
)

func encryptFixture(t *testing.T, format string, plain []byte, recipient, encryptedRegex string) []byte {
	t.Helper()
	needSops(t)
	args := []string{"--config", "/dev/null", "encrypt", "--input-type", format, "--output-type", format, "--age", recipient}
	if encryptedRegex != "" {
		args = append(args, "--encrypted-regex", encryptedRegex)
	}
	cmd := exec.Command("sops", append(args, "--filename-override", "fixture."+format)...)
	cmd.Stdin = bytes.NewReader(plain)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sops encrypt: %v: %s", err, stderr.Bytes())
	}
	return out
}
