// Package escape makes untrusted text safe to draw on a terminal.
//
// Everything that came from a recipe or from the server goes through here
// before it is drawn or written to a text file. Control characters (C0, C1,
// DEL), invalid UTF-8 and the invisible Unicode characters that can reorder or
// hide text (bidi overrides, zero-width characters, line separators) are
// replaced with visible escape text, so nothing can move the cursor, change
// colours, set the window title or make the SQL look different from what runs.
package escape

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Segment is a run of text that is either plain (safe as is) or an escape
// (visible text standing in for a dangerous character).
type Segment struct {
	Text   string
	Escape bool
}

// Mode controls what happens to layout characters.
type Mode int

const (
	// Inline escapes everything, newlines and tabs included: for table cells,
	// single-line fields and file names.
	Inline Mode = iota
	// Layout keeps newlines and expands tabs to spaces: for SQL and other
	// multi-line text that should keep its shape.
	Layout
)

// TabWidth is the tab stop used in Layout mode.
const TabWidth = 4

// String returns s with every dangerous character made visible.
func String(s string, mode Mode) string {
	var b strings.Builder
	for _, seg := range Segments(s, mode) {
		b.WriteString(seg.Text)
	}
	return b.String()
}

// Segments splits s into plain and escape segments, so a caller can draw the
// escapes in a different style. Joining the Text of every segment gives
// String(s, mode).
func Segments(s string, mode Mode) []Segment {
	var segs []Segment
	var plain, escaped strings.Builder
	col := 0
	flushEsc := func() {
		if escaped.Len() > 0 {
			segs = append(segs, Segment{Text: escaped.String(), Escape: true})
			escaped.Reset()
		}
	}
	flush := func() {
		if plain.Len() > 0 {
			segs = append(segs, Segment{Text: plain.String()})
			plain.Reset()
		}
	}
	// Runs of escapes collect in a builder: linear, however long the run.
	esc := func(t string) {
		flush()
		escaped.WriteString(t)
		col += len(t)
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size <= 1 {
			esc(fmt.Sprintf(`\x%02x`, s[i]))
			i++
			continue
		}
		i += size
		switch {
		case r == '\n' && mode == Layout:
			flushEsc()
			plain.WriteRune(r)
			col = 0
		case r == '\t' && mode == Layout:
			n := TabWidth - col%TabWidth
			flushEsc()
			plain.WriteString(strings.Repeat(" ", n))
			col += n
		case r < 0x20:
			esc("^" + string(rune(r+'@')))
		case r == 0x7f:
			esc("^?")
		case r >= 0x80 && r <= 0x9f:
			esc(fmt.Sprintf(`\x%02x`, r))
		case invisible(r):
			esc(fmt.Sprintf(`\u%04x`, r))
		default:
			flushEsc()
			plain.WriteRune(r)
			col++
		}
	}
	flushEsc()
	flush()
	return segs
}

// invisible reports characters that draw nothing, or draw as a blank, but
// make text differ from what it looks like: bidi controls (the "Trojan
// Source" trick), zero-width characters, the Unicode line/paragraph
// separators, the byte-order mark, the interlinear annotation characters,
// variation selectors, and everything else Unicode says to ignore when drawn.
func invisible(r rune) bool {
	if r < 0xad {
		return false // nearly all text: skip the tables
	}
	if unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
		return true // combining grapheme joiner, Hangul fillers, …
	}
	switch {
	case r == 0x2800: // braille blank
		return true
	case r >= 0x1d173 && r <= 0x1d17a: // musical formatting controls
		return true
	case r == 0x00ad: // soft hyphen
		return true
	case r == 0x061c: // Arabic letter mark
		return true
	case r == 0x180e: // Mongolian vowel separator
		return true
	case r >= 0x200b && r <= 0x200f: // zero-width space/joiners, LRM, RLM
		return true
	case r >= 0x2028 && r <= 0x202e: // line/para separators, bidi embeddings/overrides
		return true
	case r >= 0x2060 && r <= 0x206f: // word joiner, invisible operators, bidi isolates
		return true
	case r == 0xfeff: // byte-order mark / zero-width no-break space
		return true
	case r >= 0xfff9 && r <= 0xfffb: // interlinear annotation
		return true
	case r >= 0xe0000 && r <= 0xe007f: // tag characters
		return true
	}
	return false
}

// OneLine escapes s for a single line and cuts it to at most max runes,
// adding "…" when it was cut. max <= 0 means no limit.
func OneLine(s string, max int) string {
	out := String(s, Inline)
	if max > 0 && utf8.RuneCountInString(out) > max {
		r := []rune(out)
		out = string(r[:max-1]) + "…"
	}
	return out
}
