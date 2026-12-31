package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
)

// DefraDB addresses every document by the hash of its CBOR encoding. This is just enough of that
// encoding to rebuild those addresses, so a host can't show us values other than the signed ones.

var (
	errCID    = errors.New("bad CID")
	base32Raw = base32.StdEncoding.WithPadding(base32.NoPadding)
	// CID version 1, CBOR content, then a 32 byte SHA-256.
	cidPrefix = []byte{0x01, 0x71, 0x12, 0x20}
)

const (
	cborUint  = 0
	cborBytes = 2
	cborText  = 3
	cborList  = 4
	cborMap   = 5
)

func cborHead(major byte, n uint64) []byte {
	major <<= 5
	switch {
	case n < 24:
		return []byte{major | byte(n)}
	case n < 1<<8:
		return []byte{major | 24, byte(n)}
	case n < 1<<16:
		return binary.BigEndian.AppendUint16([]byte{major | 25}, uint16(n))
	case n < 1<<32:
		return binary.BigEndian.AppendUint32([]byte{major | 26}, uint32(n))
	}
	return binary.BigEndian.AppendUint64([]byte{major | 27}, n)
}

func encodeUint(n uint64) []byte  { return cborHead(cborUint, n) }
func encodeText(s string) []byte  { return append(cborHead(cborText, uint64(len(s))), s...) }
func encodeBytes(b []byte) []byte { return append(cborHead(cborBytes, uint64(len(b))), b...) }

// encodeMap sorts keys by length first, like DefraDB does.
func encodeMap(m map[string][]byte) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) < len(keys[j])
		}
		return keys[i] < keys[j]
	})
	out := cborHead(cborMap, uint64(len(m)))
	for _, k := range keys {
		out = append(append(out, encodeText(k)...), m[k]...)
	}
	return out
}

func cidOf(content []byte) string {
	sum := sha256.Sum256(content)
	return "b" + strings.ToLower(base32Raw.EncodeToString(slices.Concat(cidPrefix, sum[:])))
}

func decodeCID(s string) ([]byte, error) {
	digits, ok := strings.CutPrefix(s, "b")
	raw, err := base32Raw.DecodeString(strings.ToUpper(digits))
	// A fixed length also means a CID can't pass as an inner node of the Merkle tree.
	if !ok || err != nil || len(raw) != 36 || !bytes.HasPrefix(raw, cidPrefix) {
		return nil, errCID
	}
	return raw, nil
}

// merkleRoot is DefraDB's tree over sorted CIDs. An odd node at the end is paired with itself.
func merkleRoot(cids []string) (string, error) {
	if len(cids) == 0 {
		return "", errCID
	}
	layer := make([][]byte, len(cids))
	for i, c := range cids {
		raw, err := decodeCID(c)
		if err != nil {
			return "", err
		}
		layer[i] = raw
	}
	slices.SortFunc(layer, bytes.Compare)
	for i, raw := range layer {
		sum := sha256.Sum256(raw)
		layer[i] = sum[:]
	}
	for len(layer) > 1 {
		var next [][]byte
		for i := 0; i < len(layer); i += 2 {
			sum := sha256.Sum256(slices.Concat(layer[i], layer[min(i+1, len(layer)-1)]))
			next = append(next, sum[:])
		}
		layer = next
	}
	return hex.EncodeToString(layer[0]), nil
}

// document is how DefraDB stores a row: one CID per field, and one CID over all of those.
type document struct {
	Schema string      `json:"collectionVersionId"`
	Links  []fieldLink `json:"links"`
}

type fieldLink struct {
	CID   string `json:"cid"`
	Field string `json:"fieldName"`
}

// fieldCID is the address of one field in a document that was never updated. Chain data isn't.
func fieldCID(schema, field string, value []byte) string {
	return cidOf(encodeMap(map[string][]byte{"delta": encodeMap(map[string][]byte{"lww": encodeMap(map[string][]byte{
		"fieldName":           encodeText(field),
		"priority":            encodeUint(1),
		"collectionVersionID": encodeText(schema),
		"data":                encodeBytes(value),
	})})}))
}

// address rebuilds the document's CID from its field CIDs.
func (d document) address() (string, error) {
	fields := slices.Clone(d.Links)
	sort.Slice(fields, func(i, j int) bool { return fields[i].CID < fields[j].CID })
	links := cborHead(cborList, uint64(len(fields)))
	for _, f := range fields {
		raw, err := decodeCID(f.CID)
		if err != nil {
			return "", err
		}
		// CBOR tag 42 marks a CID, which starts with a zero byte.
		link := append([]byte{0xd8, 42}, encodeBytes(append([]byte{0}, raw...))...)
		links = append(links, encodeMap(map[string][]byte{"name": encodeText(f.Field), "link": link})...)
	}
	return cidOf(encodeMap(map[string][]byte{
		"links": links,
		"delta": encodeMap(map[string][]byte{"composite": encodeMap(map[string][]byte{
			"priority":            encodeUint(1),
			"status":              encodeUint(1),
			"collectionVersionID": encodeText(d.Schema),
		})}),
	})), nil
}
