package sqlscan

import (
	"fmt"
	"strings"
)

// TokenKind is the kind of a lexical token in MySQL SQL.
type TokenKind int

const (
	TokSpace TokenKind = iota
	TokComment
	TokString      // '…' or "…" (MySQL treats "…" as a string unless ANSI_QUOTES)
	TokQuotedIdent // `…`
	TokWord        // identifiers and keywords
	TokNumber
	TokSemicolon
	TokPunct
)

// Token is one lexical token. Text is the exact source text.
type Token struct {
	Kind TokenKind
	Text string
	// Executable is set on /*! … */ comments, which MySQL and MariaDB run as
	// SQL, and on /*M! … */ comments, which only MariaDB does.
	Executable bool
}

// Tokenize splits SQL into tokens the way MySQL's lexer does for the parts
// that matter here: quotes (with backslash escapes and doubled quotes),
// quoted identifiers and the three comment styles. It fails on an
// unterminated string, identifier or comment. Concatenating every token's
// Text gives back the input exactly.
func Tokenize(sql string) ([]Token, error) {
	var toks []Token
	i, n := 0, len(sql)
	for i < n {
		c := sql[i]
		start := i
		switch {
		case strings.HasPrefix(sql[i:], bom):
			// SQLite skips a byte-order mark wherever it is, so it must not
			// hide the keyword after it inside a longer "word".
			i += len(bom)
			toks = append(toks, Token{Kind: TokSpace, Text: bom})

		case isSpace(c):
			for i < n && isSpace(sql[i]) {
				i++
			}
			toks = append(toks, Token{Kind: TokSpace, Text: sql[start:i]})

		case c == '#' || (c == '-' && i+1 < n && sql[i+1] == '-' && (i+2 == n || isDashCommentFollower(sql[i+2]))):
			for i < n && sql[i] != '\n' {
				i++
			}
			toks = append(toks, Token{Kind: TokComment, Text: sql[start:i]})

		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("unterminated /* comment at byte %d", start)
			}
			i = i + 2 + end + 2
			text := sql[start:i]
			toks = append(toks, Token{Kind: TokComment, Text: text, Executable: executablePrefix(text) != ""})

		case c == '\'' || c == '"':
			j, err := scanQuoted(sql, i, c, true)
			if err != nil {
				return nil, err
			}
			i = j
			toks = append(toks, Token{Kind: TokString, Text: sql[start:i]})

		case c == '`':
			j, err := scanQuoted(sql, i, c, false)
			if err != nil {
				return nil, err
			}
			i = j
			toks = append(toks, Token{Kind: TokQuotedIdent, Text: sql[start:i]})

		case c == ';':
			i++
			toks = append(toks, Token{Kind: TokSemicolon, Text: ";"})

		case isDigit(c):
			for i < n && (isWordByte(sql[i]) || sql[i] == '.') {
				i++
			}
			toks = append(toks, Token{Kind: TokNumber, Text: sql[start:i]})

		case isWordByte(c):
			for i < n && isWordByte(sql[i]) {
				i++
			}
			toks = append(toks, Token{Kind: TokWord, Text: sql[start:i]})

		default:
			i++
			toks = append(toks, Token{Kind: TokPunct, Text: sql[start:i]})
		}
	}
	return toks, nil
}

// executablePrefix is the opening of a comment the server runs as SQL, or "".
func executablePrefix(comment string) string {
	for _, p := range []string{"/*!", "/*M!"} {
		if strings.HasPrefix(comment, p) {
			return p
		}
	}
	return ""
}

// scanQuoted returns the index just past the closing quote of the quoted run
// starting at sql[i]. A doubled quote is an escaped quote; with backslash set,
// a backslash escapes the next byte.
func scanQuoted(sql string, i int, q byte, backslash bool) (int, error) {
	start := i
	i++
	for i < len(sql) {
		switch c := sql[i]; {
		case backslash && c == '\\':
			i += 2
		case c == q:
			if i+1 < len(sql) && sql[i+1] == q {
				i += 2
				continue
			}
			return i + 1, nil
		default:
			i++
		}
	}
	what := "string"
	if q == '`' {
		what = "quoted identifier"
	}
	return 0, fmt.Errorf("unterminated %s (%c) starting at byte %d", what, q, start)
}

const bom = "\uFEFF"

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// MySQL needs whitespace or a control character after "--" for a comment.
func isDashCommentFollower(c byte) bool { return c <= ' ' }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || isDigit(c) || (c|0x20 >= 'a' && c|0x20 <= 'z') || c >= 0x80
}
