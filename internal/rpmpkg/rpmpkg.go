// Package rpmpkg reads RPM package files without rpm: the name, the OpenPGP signatures and the payload digest,
// so a package can be checked against a pinned key before anything trusts it. It also reads newc cpio archives.
package rpmpkg

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// Header and signature tags.
const (
	TagName              = 1000
	TagPayloadDigest     = 5092
	TagPayloadDigestAlgo = 5093

	SigDSA = 267
	SigRSA = 268
	// SigOpenPGP holds base64 OpenPGP header signatures (rpm 6).
	SigOpenPGP = 278
	SigPGP     = 1002
	SigGPG     = 1005
)

// Entry types.
const (
	TypeInt32       = 4
	TypeString      = 6
	TypeBin         = 7
	TypeStringArray = 8
	TypeI18NString  = 9
)

// PGP hash algorithm ids used by the payload digest.
const (
	HashSHA256 = 8
	HashSHA384 = 9
	HashSHA512 = 10
	HashSHA224 = 11
)

var (
	leadMagic   = []byte{0xed, 0xab, 0xee, 0xdb}
	headerMagic = []byte{0x8e, 0xad, 0xe8, 0x01}

	// ErrUnsigned is a package without an OpenPGP signature.
	ErrUnsigned = errors.New("package is not signed")
)

const leadSize = 96

type entry struct {
	typ, offset, count uint32
}

type header struct {
	entries map[uint32]entry
	store   []byte
}

// readHeader reads the header structure at off and returns it with the offset just past it.
func readHeader(data []byte, off int) (*header, int, error) {
	if len(data) < off+16 || !bytes.Equal(data[off:off+4], headerMagic) {
		return nil, 0, errors.New("not an rpm header")
	}
	n := int64(binary.BigEndian.Uint32(data[off+8:]))
	size := int64(binary.BigEndian.Uint32(data[off+12:]))
	idx := int64(off) + 16
	store := idx + 16*n
	end := store + size
	if n > 1<<16 || end > int64(len(data)) {
		return nil, 0, errors.New("truncated rpm header")
	}
	h := &header{entries: map[uint32]entry{}, store: data[store:end]}
	for i := range n {
		e := data[idx+16*i:]
		tag := binary.BigEndian.Uint32(e)
		h.entries[tag] = entry{typ: binary.BigEndian.Uint32(e[4:]), offset: binary.BigEndian.Uint32(e[8:]), count: binary.BigEndian.Uint32(e[12:])}
	}
	return h, int(end), nil
}

func (h *header) strings(tag uint32) []string {
	e, ok := h.entries[tag]
	if !ok || e.offset > uint32(len(h.store)) {
		return nil
	}
	switch e.typ {
	case TypeString, TypeStringArray, TypeI18NString:
	default:
		return nil
	}
	n := e.count
	if e.typ == TypeString {
		n = 1
	}
	rest := h.store[e.offset:]
	var out []string
	for range n {
		i := bytes.IndexByte(rest, 0)
		if i < 0 {
			break
		}
		out = append(out, string(rest[:i]))
		rest = rest[i+1:]
	}
	return out
}

func (h *header) bin(tag uint32) []byte {
	e, ok := h.entries[tag]
	if !ok || e.typ != TypeBin || uint64(e.offset)+uint64(e.count) > uint64(len(h.store)) {
		return nil
	}
	return h.store[e.offset : e.offset+e.count]
}

func (h *header) int32(tag uint32) (uint32, bool) {
	e, ok := h.entries[tag]
	if !ok || e.typ != TypeInt32 || e.count < 1 || uint64(e.offset)+4 > uint64(len(h.store)) {
		return 0, false
	}
	return binary.BigEndian.Uint32(h.store[e.offset:]), true
}

// Package is a parsed RPM file.
type Package struct {
	sig, hdr *header
	// header is the main header as stored, which header-only signatures cover.
	header  []byte
	payload []byte
}

// Parse reads the lead, the signature header and the main header of an RPM file.
func Parse(data []byte) (*Package, error) {
	if len(data) < leadSize || !bytes.Equal(data[:4], leadMagic) {
		return nil, errors.New("not an rpm package")
	}
	sig, end, err := readHeader(data, leadSize)
	if err != nil {
		return nil, fmt.Errorf("signature header: %w", err)
	}
	// The signature header is padded to 8 bytes; the lead is 96 bytes, so the absolute offset aligns too.
	end += (8 - end%8) % 8
	hdr, hend, err := readHeader(data, end)
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	return &Package{sig: sig, hdr: hdr, header: data[end:hend], payload: data[hend:]}, nil
}

// Name is the package name from the header.
func (p *Package) Name() string {
	if s := p.hdr.strings(TagName); len(s) > 0 {
		return s[0]
	}
	return ""
}

// Verify checks that a key in keyring signed the package. A header-only signature also needs the payload to
// match the digest the signed header records.
func (p *Package) Verify(keyring openpgp.EntityList) error {
	var headerSigs, fullSigs [][]byte
	for _, t := range []uint32{SigRSA, SigDSA} {
		if b := p.sig.bin(t); b != nil {
			headerSigs = append(headerSigs, b)
		}
	}
	for _, s := range p.sig.strings(SigOpenPGP) {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s)); err == nil {
			headerSigs = append(headerSigs, b)
		}
	}
	for _, t := range []uint32{SigPGP, SigGPG} {
		if b := p.sig.bin(t); b != nil {
			fullSigs = append(fullSigs, b)
		}
	}
	if len(headerSigs)+len(fullSigs) == 0 {
		return ErrUnsigned
	}
	var last error
	for _, s := range headerSigs {
		if _, err := openpgp.CheckDetachedSignature(keyring, bytes.NewReader(p.header), bytes.NewReader(s), nil); err != nil {
			last = err
			continue
		}
		return p.checkPayload()
	}
	for _, s := range fullSigs {
		signed := io.MultiReader(bytes.NewReader(p.header), bytes.NewReader(p.payload))
		if _, err := openpgp.CheckDetachedSignature(keyring, signed, bytes.NewReader(s), nil); err != nil {
			last = err
			continue
		}
		return nil
	}
	return fmt.Errorf("no valid signature by the given key: %w", last)
}

func (p *Package) checkPayload() error {
	algo, ok := p.hdr.int32(TagPayloadDigestAlgo)
	digests := p.hdr.strings(TagPayloadDigest)
	if !ok || len(digests) == 0 {
		return errors.New("signed header records no payload digest, so the payload cannot be verified")
	}
	var h hash.Hash
	switch algo {
	case HashSHA256:
		h = sha256.New()
	case HashSHA224:
		h = sha256.New224()
	case HashSHA384:
		h = sha512.New384()
	case HashSHA512:
		h = sha512.New()
	default:
		return fmt.Errorf("unsupported payload digest algorithm %d", algo)
	}
	h.Write(p.payload)
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, digests[0]) {
		return fmt.Errorf("payload digest mismatch: got %s, header has %s", got, digests[0])
	}
	return nil
}

// CPIOFiles returns the regular files of a newc ("070701" or "070702") cpio archive, such as rpm2cpio prints,
// keyed by path without a leading "./" or "/".
func CPIOFiles(data []byte) (map[string][]byte, error) {
	files := map[string][]byte{}
	off := 0
	for {
		if len(data) < off+110 {
			return nil, errors.New("truncated cpio archive")
		}
		h := data[off : off+110]
		if m := string(h[:6]); m != "070701" && m != "070702" {
			return nil, fmt.Errorf("unsupported cpio format %q", m)
		}
		field := func(i int) (int, error) {
			var v uint32
			_, err := fmt.Sscanf(string(h[6+8*i:14+8*i]), "%08x", &v)
			return int(v), err
		}
		mode, err := field(1)
		if err != nil {
			return nil, err
		}
		size, err := field(6)
		if err != nil {
			return nil, err
		}
		nameSize, err := field(11)
		if err != nil {
			return nil, err
		}
		nameEnd := off + 110 + nameSize
		dataStart := (nameEnd + 3) &^ 3
		dataEnd := dataStart + size
		if nameSize < 1 || dataEnd > len(data) || dataEnd < dataStart {
			return nil, errors.New("truncated cpio archive")
		}
		name := string(data[off+110 : nameEnd-1])
		if name == "TRAILER!!!" {
			return files, nil
		}
		if mode&0o170000 == 0o100000 {
			files[strings.TrimPrefix(strings.TrimPrefix(name, "."), "/")] = data[dataStart:dataEnd]
		}
		off = (dataEnd + 3) &^ 3
	}
}
