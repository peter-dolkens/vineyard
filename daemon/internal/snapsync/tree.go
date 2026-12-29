// Package snapsync sends machine snapshots as deltas: after one full snapshot, only what changed.
//
// A snapshot travels as a JSON tree (see shape.go for its wire shape). Both ends hold the last state
// they agreed on, named by the source's epoch (one per daemon run) and sequence number and fixed by a
// digest of its canonical serialization. A delta names the state it applies to (its base) and the
// digest of the state it produces; the receiver applies it only to that exact base, checks the
// digest of the result, and asks for a full snapshot whenever anything does not match. The digest is
// the source's own and passes through relays unchanged, so integrity is end to end.
package snapsync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"unicode/utf8"
)

// A tree is what encoding/json decodes into with UseNumber: map[string]any, []any, string,
// json.Number, bool and nil. Trees are never modified once built; Apply copies what it changes and
// shares the rest, so a state can be held by several streams at once.

// Decode parses JSON into a tree, keeping numbers exact.
func Decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

// Canonical serializes a tree so that every implementation gets the same bytes: object keys sorted
// by their UTF-16 code units (the order JavaScript's sort gives, and for the ASCII keys snapshots use,
// plain byte order), no whitespace, strings escaped the way JSON.stringify escapes them (only '"',
// '\\' and control characters; no HTML escaping), and numbers in their shortest round-trip form:
// integers as digits, other numbers as ES2015 Number#toString formats them, which is also what Go's
// encoding/json writes for a float64.
func Canonical(v any) []byte {
	var b bytes.Buffer
	writeCanon(&b, v)
	return b.Bytes()
}

// Digest is the state digest: hex SHA-256 of the canonical form, cut to 128 bits.
func Digest(v any) string {
	sum := sha256.Sum256(Canonical(v))
	return hex.EncodeToString(sum[:16])
}

// ContentHash is the full hex SHA-256 of a tree's canonical form, used to key shared catalogues.
func ContentHash(v any) string {
	sum := sha256.Sum256(Canonical(v))
	return hex.EncodeToString(sum[:])
}

func writeCanon(b *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case json.Number:
		b.WriteString(canonNumber(string(t)))
	case float64:
		b.WriteString(formatFloat(t))
	case string:
		writeString(b, t)
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanon(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, compareUTF16)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			writeCanon(b, t[k])
		}
		b.WriteByte('}')
	default:
		// Not a tree value: canonicalize whatever JSON it marshals to.
		raw, err := json.Marshal(t)
		if err != nil {
			b.WriteString("null")
			return
		}
		tv, err := Decode(raw)
		if err != nil {
			b.WriteString("null")
			return
		}
		writeCanon(b, tv)
	}
}

// canonNumber rewrites a JSON number literal in its canonical form.
func canonNumber(s string) string {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10)
	}
	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return strconv.FormatUint(u, 10)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	return formatFloat(f)
}

// formatFloat formats like ES2015 Number#toString (and Go's encoding/json for float64).
func formatFloat(f float64) string {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return "null"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	abs := math.Abs(f)
	if abs < 1e-6 || abs >= 1e21 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		// Go writes e-07 where JavaScript writes e-7.
		if n := len(s); n >= 4 && s[n-4] == 'e' && s[n-2] == '0' {
			s = s[:n-2] + s[n-1:]
		}
		return s
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func writeString(b *bytes.Buffer, s string) {
	const hexDigits = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"':
				b.WriteString(`\"`)
			case c == '\\':
				b.WriteString(`\\`)
			case c == '\b':
				b.WriteString(`\b`)
			case c == '\f':
				b.WriteString(`\f`)
			case c == '\n':
				b.WriteString(`\n`)
			case c == '\r':
				b.WriteString(`\r`)
			case c == '\t':
				b.WriteString(`\t`)
			case c < 0x20:
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0xF])
			default:
				b.WriteByte(c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteString("\ufffd") // what a JSON decoder turns invalid UTF-8 into
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// compareUTF16 orders strings by UTF-16 code units, as JavaScript's default sort does.
func compareUTF16(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < utf8.RuneSelf && b[i] < utf8.RuneSelf {
				return int(a[i]) - int(b[i])
			}
			return compareRunes(a, b)
		}
	}
	return len(a) - len(b)
}

func compareRunes(a, b string) int {
	ar, br := []rune(a), []rune(b)
	for i := 0; i < len(ar) && i < len(br); i++ {
		if ar[i] == br[i] {
			continue
		}
		au, bu := utf16Units(ar[i]), utf16Units(br[i])
		if au[0] != bu[0] {
			return int(au[0]) - int(bu[0])
		}
		return int(au[1]) - int(bu[1])
	}
	return len(ar) - len(br)
}

func utf16Units(r rune) [2]uint16 {
	if r < 0x10000 {
		return [2]uint16{uint16(r), 0}
	}
	r -= 0x10000
	return [2]uint16{uint16(0xD800 + (r >> 10)), uint16(0xDC00 + (r & 0x3FF))}
}

// Equal reports whether two trees are the same value.
func Equal(a, b any) bool {
	switch at := a.(type) {
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		if mapPtr(at) == mapPtr(bt) {
			return true // trees are immutable: the same map is the same value
		}
		for k, av := range at {
			bv, ok := bt[k]
			if !ok || !Equal(av, bv) {
				return false
			}
		}
		return true
	case []any:
		bt, ok := b.([]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for i := range at {
			if !Equal(at[i], bt[i]) {
				return false
			}
		}
		return true
	case json.Number:
		bt, ok := b.(json.Number)
		return ok && (at == bt || canonNumber(string(at)) == canonNumber(string(bt)))
	case string:
		bt, ok := b.(string)
		return ok && at == bt
	case bool:
		bt, ok := b.(bool)
		return ok && at == bt
	case nil:
		return b == nil
	}
	return false
}

// errf builds an apply error.
func errf(format string, args ...any) error { return fmt.Errorf(format, args...) }
