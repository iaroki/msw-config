package rpmpkg_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"msw/internal/rpmpkg"
	"msw/internal/testsys"
)

func entity(t *testing.T) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity("RPM test", "", "rpm@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestVerify(t *testing.T) {
	signer, other := entity(t), entity(t)
	payload := []byte("compressed payload")
	for _, c := range []struct {
		name string
		rpm  testsys.RPM
		key  *openpgp.Entity
		want string
	}{
		{"header signature", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer}, signer, ""},
		{"rpm 6 base64 signature", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer, OpenPGP: true}, signer, ""},
		{"header and payload signature", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer, Full: true}, signer, ""},
		{"other key", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer}, other, "no valid signature"},
		{"tampered payload", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer, Tamper: []byte("evil payload")}, signer, "payload digest mismatch"},
		{"tampered payload, full signature", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer, Full: true, Tamper: []byte("evil")}, signer, "no valid signature"},
		{"no payload digest", testsys.RPM{Name: "demo-release", Payload: payload, Signer: signer, NoDigest: true}, signer, "no payload digest"},
	} {
		t.Run(c.name, func(t *testing.T) {
			data, err := c.rpm.Build()
			if err != nil {
				t.Fatal(err)
			}
			p, err := rpmpkg.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if p.Name() != "demo-release" {
				t.Fatalf("name %q", p.Name())
			}
			err = p.Verify(openpgp.EntityList{c.key})
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("verify: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("verify: %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := rpmpkg.Parse([]byte("<html>not found</html>")); err == nil {
		t.Fatal("parsed an html page")
	}
	data, err := testsys.RPM{Name: "x", Payload: []byte("p"), Signer: entity(t)}.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rpmpkg.Parse(data[:120]); err == nil {
		t.Fatal("parsed a truncated package")
	}
}

func TestUnsigned(t *testing.T) {
	data, err := testsys.RPM{Name: "x", Payload: []byte("p"), Signer: entity(t)}.Build()
	if err != nil {
		t.Fatal(err)
	}
	// Turn the signature tag into an unknown one.
	i := strings.Index(string(data[96:]), "\x00\x00\x01\x0c")
	data[96+i+3] = 0x0d
	p, err := rpmpkg.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Verify(nil); !errors.Is(err, rpmpkg.ErrUnsigned) {
		t.Fatalf("verify: %v", err)
	}
}

func TestCPIOFiles(t *testing.T) {
	files, err := rpmpkg.CPIOFiles(testsys.CPIO(map[string][]byte{
		"etc/pki/rpm-gpg/RPM-GPG-KEY-demo": []byte("key"),
		"etc/yum.repos.d/demo.repo":        []byte("[demo]\nenabled=1\n"),
		"empty":                            nil,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if string(files["etc/pki/rpm-gpg/RPM-GPG-KEY-demo"]) != "key" || string(files["etc/yum.repos.d/demo.repo"]) != "[demo]\nenabled=1\n" || len(files) != 3 {
		t.Fatalf("files: %q", files)
	}
	if _, err := rpmpkg.CPIOFiles([]byte("070701zz")); err == nil {
		t.Fatal("parsed a truncated archive")
	}
}
