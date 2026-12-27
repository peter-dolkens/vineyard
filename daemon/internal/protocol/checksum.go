package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

// Integrity checks for bulk data, end to end (relays pass these fields on untouched):
//
//   - every chunk of a file or upgrade upload carries the CRC-32C of its decoded bytes (CRC), which
//     the receiver checks before writing it;
//   - a chunk that resumes an interrupted upload carries the SHA-256 of everything before it
//     (Prefix), which the receiver checks against what it already holds before appending;
//   - the whole file's SHA-256 is checked once the last chunk is in, as before;
//   - a transcript page carries the CRC-32C of its entries, and on request (TranscriptArgs.HashTo)
//     the daemon returns the SHA-256 of every entry up to an offset, so a whole download can be
//     checked against the file it came from.
//
// Fields are optional: older daemons and viewers neither send nor check them.

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ChunkCRC is the hex CRC-32C of b.
func ChunkCRC(b []byte) string { return fmt.Sprintf("%08x", crc32.Checksum(b, castagnoli)) }

// NormalizeEntry is a transcript line as it travels: compact JSON, HTML-escaped the way
// encoding/json escapes a RawMessage, so the bytes a viewer receives are the bytes checksummed.
func NormalizeEntry(line []byte) []byte {
	var c bytes.Buffer
	if json.Compact(&c, line) != nil {
		return nil
	}
	var e bytes.Buffer
	json.HTMLEscape(&e, c.Bytes())
	return e.Bytes()
}

// EntriesCRC is the hex CRC-32C of entries, each followed by a newline.
func EntriesCRC(entries []json.RawMessage) string {
	h := crc32.New(castagnoli)
	for _, e := range entries {
		h.Write(e)
		h.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%08x", h.Sum32())
}

// EntriesSHA256 is the hex SHA-256 of entries, each followed by a newline: what a transcript's
// local copy holds.
func EntriesSHA256(entries []json.RawMessage) string {
	h := sha256.New()
	for _, e := range entries {
		h.Write(e)
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// FilePrefixSHA256 is the hex SHA-256 of the first n bytes of the file at path.
func FilePrefixSHA256(path string, n int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyN(h, f, n); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PrefixSHA256 is the hex SHA-256 of b.
func PrefixSHA256(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
