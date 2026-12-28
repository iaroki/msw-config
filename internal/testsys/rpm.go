package testsys

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// RPM describes a minimal RPM file for tests: a name, a payload and an OpenPGP signature.
type RPM struct {
	Name    string
	Payload []byte
	Signer  *openpgp.Entity
	// Full signs header and payload (tag 1002) instead of the header alone (tag 268).
	Full bool
	// OpenPGP stores the header signature base64-encoded in tag 278, as rpm 6 does.
	OpenPGP bool
	// NoDigest leaves the payload digest out of the header.
	NoDigest bool
	// Tamper replaces the payload after signing.
	Tamper []byte
}

type hentry struct {
	tag, typ, count uint32
	data            []byte
}

func encodeHeader(es []hentry) []byte {
	sort.Slice(es, func(i, j int) bool { return es[i].tag < es[j].tag })
	var store, index bytes.Buffer
	for _, e := range es {
		if e.typ == 4 {
			for store.Len()%4 != 0 {
				store.WriteByte(0)
			}
		}
		for _, v := range []uint32{e.tag, e.typ, uint32(store.Len()), e.count} {
			_ = binary.Write(&index, binary.BigEndian, v)
		}
		store.Write(e.data)
	}
	var out bytes.Buffer
	out.Write([]byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0})
	_ = binary.Write(&out, binary.BigEndian, uint32(len(es)))
	_ = binary.Write(&out, binary.BigEndian, uint32(store.Len()))
	out.Write(index.Bytes())
	out.Write(store.Bytes())
	return out.Bytes()
}

func cstr(s string) []byte { return append([]byte(s), 0) }

// Build returns the RPM file.
func (r RPM) Build() ([]byte, error) {
	es := []hentry{{tag: 1000, typ: 6, count: 1, data: cstr(r.Name)}}
	if !r.NoDigest {
		sum := sha256.Sum256(r.Payload)
		algo := binary.BigEndian.AppendUint32(nil, 8)
		es = append(es, hentry{tag: 5092, typ: 8, count: 1, data: cstr(hex.EncodeToString(sum[:]))}, hentry{tag: 5093, typ: 4, count: 1, data: algo})
	}
	hdr := encodeHeader(es)
	var sig bytes.Buffer
	signed := slices.Clone(hdr)
	if r.Full {
		signed = append(signed, r.Payload...)
	}
	cfg := &packet.Config{}
	if err := openpgp.DetachSign(&sig, r.Signer, bytes.NewReader(signed), cfg); err != nil {
		return nil, err
	}
	var sigEntries []hentry
	switch {
	case r.OpenPGP:
		sigEntries = append(sigEntries, hentry{tag: 278, typ: 8, count: 1, data: cstr(base64.StdEncoding.EncodeToString(sig.Bytes()))})
	case r.Full:
		sigEntries = append(sigEntries, hentry{tag: 1002, typ: 7, count: uint32(sig.Len()), data: sig.Bytes()})
	default:
		sigEntries = append(sigEntries, hentry{tag: 268, typ: 7, count: uint32(sig.Len()), data: sig.Bytes()})
	}
	var out bytes.Buffer
	lead := make([]byte, 96)
	copy(lead, []byte{0xed, 0xab, 0xee, 0xdb, 3, 0})
	copy(lead[10:], r.Name)
	lead[79] = 5
	out.Write(lead)
	out.Write(encodeHeader(sigEntries))
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	out.Write(hdr)
	payload := r.Payload
	if r.Tamper != nil {
		payload = r.Tamper
	}
	out.Write(payload)
	return out.Bytes(), nil
}

// CPIO returns a newc cpio archive of regular files, as rpm2cpio prints a payload.
func CPIO(files map[string][]byte) []byte {
	var b bytes.Buffer
	pad := func() {
		for b.Len()%4 != 0 {
			b.WriteByte(0)
		}
	}
	entry := func(name string, mode int, data []byte) {
		fmt.Fprintf(&b, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", 0, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
		b.WriteString(name)
		b.WriteByte(0)
		pad()
		b.Write(data)
		pad()
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		entry("./"+n, 0o100644, files[n])
	}
	entry("TRAILER!!!", 0, nil)
	return b.Bytes()
}
