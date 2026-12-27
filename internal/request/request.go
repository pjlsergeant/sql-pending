// Package request validates POST /operations bodies (spec §4.3). It checks
// shape only; the operation core resolves the target and caps the timeout.
package request

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pjlsergeant/sql-pending/internal/jsonstrict"
)

// Limits.
const (
	MaxBody        = 256 << 10
	MaxSQLBytes    = 100 << 10
	MaxWhyChars    = 300
	DefaultTimeout = 10
)

// Body is a validated request.
type Body struct {
	Target     string // "" means the agent's default
	Why        string
	SQL        string
	Timeout    int // 0 means the default
	HasTimeout bool
}

// Error is a validation failure with a code and a message for the agent.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func bad(format string, a ...any) error {
	return &Error{Code: "validation_error", Msg: fmt.Sprintf(format, a...)}
}

var targetPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Parse validates a request body.
func Parse(data []byte) (*Body, error) {
	if len(data) > MaxBody {
		return nil, &Error{Code: "too_large", Msg: fmt.Sprintf("request body is %d bytes; the limit is %d", len(data), MaxBody)}
	}
	if !utf8.Valid(data) {
		return nil, bad("request body is not valid UTF-8")
	}
	fields, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	if !jsonstrict.SurrogatesPaired(data) {
		return nil, bad("request has a \\u escape that is half of a surrogate pair; it can't be decoded without changing your text")
	}
	b := &Body{}
	seen := map[string]bool{}
	for _, f := range fields {
		seen[f.key] = true
		switch f.key {
		case "target":
			if b.Target, err = stringField(f); err != nil {
				return nil, err
			}
			if !targetPattern.MatchString(b.Target) {
				return nil, bad("target %q is not a target name (GET /targets lists yours)", oneLine(b.Target))
			}
		case "why":
			if b.Why, err = stringField(f); err != nil {
				return nil, err
			}
		case "sql":
			if b.SQL, err = stringField(f); err != nil {
				return nil, err
			}
		case "timeout":
			if b.Timeout, err = intField(f); err != nil {
				return nil, err
			}
			b.HasTimeout = true
			if b.Timeout < 1 {
				return nil, bad("timeout must be at least 1 second")
			}
		default:
			return nil, bad("unknown key %q (allowed: target, why, sql, timeout)", oneLine(f.key))
		}
	}
	for _, k := range []string{"why", "sql"} {
		if !seen[k] {
			return nil, bad("missing required key %q", k)
		}
	}
	if n := utf8.RuneCountInString(b.Why); n < 1 || n > MaxWhyChars {
		return nil, bad("why must be 1–%d characters, got %d", MaxWhyChars, n)
	}
	if i := strings.IndexFunc(b.Why, isControl); i >= 0 {
		return nil, bad("why must be plain text on one line; it has control character %U", []rune(b.Why[i:])[0])
	}
	if n := len(b.SQL); n < 1 || n > MaxSQLBytes {
		return nil, bad("sql must be 1 byte to %d KB, got %d bytes", MaxSQLBytes>>10, n)
	}
	if i := strings.IndexFunc(b.SQL, func(r rune) bool { return isControl(r) && r != '\n' && r != '\t' && r != '\r' }); i >= 0 {
		return nil, bad("sql has control character %U; only tab, newline and carriage return are allowed", []rune(b.SQL[i:])[0])
	}
	return b, nil
}

func isControl(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }

type field struct {
	key string
	raw json.RawMessage
}

// decodeObject reads exactly one JSON object, keeping fields in order and
// rejecting duplicate keys and trailing data.
func decodeObject(data []byte) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, bad("not valid JSON: %v", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, bad("request must be a JSON object")
	}
	seen := map[string]bool{}
	var fields []field
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, bad("not valid JSON: %v", err)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, bad("not valid JSON: expected a key")
		}
		if seen[key] {
			return nil, bad("duplicate key %q", oneLine(key))
		}
		seen[key] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, bad("not valid JSON: %v", err)
		}
		fields = append(fields, field{key, raw})
	}
	if _, err := dec.Token(); err != nil {
		return nil, bad("not valid JSON: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, bad("not valid JSON: unexpected data after the object")
	}
	return fields, nil
}

var intLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,8})$`)

func intField(f field) (int, error) {
	s := string(bytes.TrimSpace(f.raw))
	if !intLiteral.MatchString(s) {
		return 0, bad("%s must be a whole number (not a string, decimal or exponent), got %s", f.key, oneLine(s))
	}
	return strconv.Atoi(s)
}

func stringField(f field) (string, error) {
	raw := bytes.TrimSpace(f.raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", bad("%s must be a string, got %s", f.key, oneLine(string(raw)))
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", bad("%s: %v", f.key, err)
	}
	return s, nil
}

func oneLine(s string) string {
	if len(s) > 40 {
		s = s[:40] + "…"
	}
	return strings.ReplaceAll(s, "\n", " ")
}
