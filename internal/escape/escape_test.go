package escape

import (
	"strings"
	"testing"
)

// Snapshot tests: what hostile input looks like once drawn.
func TestStringSnapshots(t *testing.T) {
	cases := []struct {
		name string
		in   string
		mode Mode
		want string
	}{
		{"plain", "hello, world", Inline, "hello, world"},
		{"unicode kept", "café ☕ 日本", Inline, "café ☕ 日本"},
		{"ansi colour", "\x1b[31mred\x1b[0m", Inline, "^[[31mred^[[0m"},
		{"window title (OSC)", "\x1b]0;pwned\x07", Inline, "^[]0;pwned^G"},
		{"OSC 52 clipboard write", "\x1b]52;c;ZXZpbA==\x1b\\", Inline, `^[]52;c;ZXZpbA==^[\`},
		{"C1 CSI as code point", "a\u009b31mb", Inline, `a\x9b31mb`},
		{"C1 OSC as code point", "\u009d0;x\u009c", Inline, `\x9d0;x\x9c`},
		{"raw C1 byte (invalid UTF-8)", "a\x9bb", Inline, `a\x9bb`},
		{"invalid UTF-8", "\xff\xfe", Inline, `\xff\xfe`},
		{"NUL and DEL", "a\x00b\x7fc", Inline, "a^@b^?c"},
		{"carriage return overwrite", "safe\rEVIL", Inline, "safe^MEVIL"},
		{"backspace overwrite", "rm\b\bls", Inline, "rm^H^Hls"},
		{"newline inline", "a\nb", Inline, "a^Jb"},
		{"tab inline", "a\tb", Inline, "a^Ib"},
		{"newline layout", "a\nb", Layout, "a\nb"},
		{"tab layout", "ab\tc\n\td", Layout, "ab  c\n    d"},
		{"CR in layout", "a\r\nb", Layout, "a^M\nb"},
		{"bidi override (trojan source)", "WHERE id = 1 \u202e-- 2 = di", Inline, `WHERE id = 1 \u202e-- 2 = di`},
		{"zero-width space", "SEL\u200bECT", Inline, `SEL\u200bECT`},
		{"BOM", "\ufeffSELECT", Inline, `\ufeffSELECT`},
		{"combining grapheme joiner", "SEL" + string(rune(0x34f)) + "ECT", Inline, "SEL" + `\` + "u034fECT"},
		{"Hangul filler", "a" + string(rune(0x3164)) + "b", Inline, "a" + `\` + "u3164b"},
		{"braille blank", "a" + string(rune(0x2800)) + "b", Inline, "a" + `\` + "u2800b"},
		{"variation selector", "a" + string(rune(0xfe0e)) + "b", Inline, "a" + `\` + "ufe0eb"},
		{"visible combining mark kept", "e" + string(rune(0x301)), Inline, "e" + string(rune(0x301))},
		{"line separator", "a\u2028b", Inline, `a\u2028b`},
		{"stored XSS payload stays text", `<script>alert(document.cookie)</script>`, Inline, `<script>alert(document.cookie)</script>`},
		{"XSS with escape", "<img src=x onerror=\x1b[2Jalert(1)>", Inline, "<img src=x onerror=^[[2Jalert(1)>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := String(c.in, c.mode)
			if got != c.want {
				t.Errorf("String(%q)\n got %q\nwant %q", c.in, got, c.want)
			}
		})
	}
}

// Whatever goes in, nothing dangerous comes out.
func TestNoDangerousOutput(t *testing.T) {
	var all strings.Builder
	for b := 0; b < 256; b++ {
		all.WriteByte(byte(b))
	}
	for r := rune(0x80); r < 0x3000; r++ {
		all.WriteRune(r)
	}
	all.WriteRune(0xfeff)
	all.WriteRune(0xe0041)
	for _, mode := range []Mode{Inline, Layout} {
		out := String(all.String(), mode)
		for _, r := range out {
			if r == '\n' && mode == Layout {
				continue
			}
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || invisible(r) || r == 0xfffd {
				t.Fatalf("mode %d: dangerous rune %U survived", mode, r)
			}
		}
	}
}

func TestSegmentsMarkEscapes(t *testing.T) {
	segs := Segments("a\x1b[1mb", Inline)
	want := []Segment{{"a", false}, {"^[", true}, {"[1mb", false}}
	if len(segs) != len(want) {
		t.Fatalf("got %#v", segs)
	}
	for i := range want {
		if segs[i] != want[i] {
			t.Fatalf("segment %d: got %#v want %#v", i, segs[i], want[i])
		}
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine("abcdef", 4); got != "abc…" {
		t.Errorf("got %q", got)
	}
	if got := OneLine("a\nb", 0); got != "a^Jb" {
		t.Errorf("got %q", got)
	}
}
