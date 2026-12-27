package sqlscan

import (
	"fmt"
	"strings"
)

// Badge kinds (spec §8).
const (
	Write              = "WRITE"
	DDL                = "DDL"
	MultipleStatements = "MULTIPLE STATEMENTS"
	NoWhere            = "NO WHERE"
	ExecutableComment  = "EXECUTABLE COMMENT"
	WritesFile         = "WRITES A FILE"
	SessionChange      = "SESSION CHANGE"
	TransactionMode    = "TRANSACTION MODE"
	Unparseable        = "UNPARSEABLE"
)

// Analysis is what the scanner found in one request's SQL.
type Analysis struct {
	Statements int
	// Badges in display order, each at most once. Use Label for text.
	Badges []string
	// Trigger names the keyword behind each badge, for messages.
	Trigger map[string]string
}

// Has reports whether a badge is present.
func (a *Analysis) Has(kind string) bool {
	for _, b := range a.Badges {
		if b == kind {
			return true
		}
	}
	return false
}

// Label is the text shown for a badge.
func (a *Analysis) Label(kind string) string {
	if kind == MultipleStatements {
		return fmt.Sprintf("%s (%d)", kind, a.Statements)
	}
	return kind
}

// NeedsStrongConfirm: these badges always need the typed confirm word (§5.2).
func (a *Analysis) NeedsStrongConfirm() bool {
	return a.Has(Write) || a.Has(DDL) || a.Has(Unparseable) || a.Has(ExecutableComment)
}

// ReadOnlyRefusal returns the first badge that makes a read-only target
// refuse the request (§4.3), or "".
func (a *Analysis) ReadOnlyRefusal() string {
	for _, k := range []string{Write, DDL, WritesFile, Unparseable, TransactionMode} {
		if a.Has(k) {
			return k
		}
	}
	return ""
}

var (
	writeWords = set("INSERT", "UPDATE", "DELETE", "REPLACE", "LOAD", "CALL", "HANDLER", "DO")
	ddlWords   = set("CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME", "GRANT", "REVOKE")
	// Words that are also SQL functions: a following "(" means the function.
	functionWords = set("INSERT", "REPLACE", "TRUNCATE")
	txnFirst      = set("START", "BEGIN", "COMMIT", "ROLLBACK", "XA", "SAVEPOINT", "RELEASE")
	sessionFirst  = set("SET", "USE", "LOCK", "UNLOCK")
	txnVariables  = set("TRANSACTION_READ_ONLY", "TX_READ_ONLY")
)

func set(words ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range words {
		m[w] = true
	}
	return m
}

// Analyze scans SQL and returns its badges. It never fails: SQL it can't
// tokenize gets the UNPARSEABLE badge.
func Analyze(sql string) *Analysis {
	a := &Analysis{Trigger: map[string]string{}}
	add := func(kind, why string) {
		if !a.Has(kind) {
			a.Badges = append(a.Badges, kind)
			a.Trigger[kind] = why
		}
	}

	toks, err := Tokenize(sql)
	if err != nil {
		add(Unparseable, err.Error())
		a.Statements = 1
		return a
	}
	toks, execErr, hadExec := expandExecutable(toks)
	if hadExec {
		add(ExecutableComment, "/*! … */")
	}
	if execErr != nil {
		add(Unparseable, "inside /*! */: "+execErr.Error())
	}

	for _, stmt := range splitStatements(toks) {
		words := significant(stmt)
		if len(words) == 0 {
			continue
		}
		a.Statements++
		scanStatement(words, add)
	}
	if a.Statements == 0 {
		a.Statements = 0
	}
	if a.Statements > 1 {
		// Keep MULTIPLE STATEMENTS near the front: it changes how the rest reads.
		a.Badges = append([]string{MultipleStatements}, a.Badges...)
		a.Trigger[MultipleStatements] = fmt.Sprintf("%d statements", a.Statements)
	}
	return a
}

// expandExecutable replaces each /*! … */ or /*M! … */ comment with the
// tokens of its contents, which the server may run as SQL (only MariaDB runs
// /*M!; for MySQL the badge is merely loud).
func expandExecutable(toks []Token) ([]Token, error, bool) {
	var out []Token
	var firstErr error
	had := false
	for _, t := range toks {
		if !t.Executable {
			out = append(out, t)
			continue
		}
		had = true
		inner := strings.TrimSuffix(strings.TrimPrefix(t.Text, executablePrefix(t.Text)), "*/")
		inner = strings.TrimLeft(inner, "0123456789")
		sub, err := Tokenize(inner)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sub, subErr, _ := expandExecutable(sub)
		if subErr != nil && firstErr == nil {
			firstErr = subErr
		}
		out = append(out, Token{Kind: TokSpace, Text: " "})
		out = append(out, sub...)
		out = append(out, Token{Kind: TokSpace, Text: " "})
	}
	return out, firstErr, had
}

func splitStatements(toks []Token) [][]Token {
	var stmts [][]Token
	var cur []Token
	for _, t := range toks {
		if t.Kind == TokSemicolon {
			stmts = append(stmts, cur)
			cur = nil
			continue
		}
		cur = append(cur, t)
	}
	return append(stmts, cur)
}

func significant(toks []Token) []Token {
	var out []Token
	for _, t := range toks {
		if t.Kind != TokSpace && t.Kind != TokComment {
			out = append(out, t)
		}
	}
	return out
}

// keyword returns the upper-cased word at i if it is a bare keyword: a word
// token not preceded by "@" (a variable) or "." (a qualified name).
func keyword(words []Token, i int) string {
	t := words[i]
	if t.Kind != TokWord {
		return ""
	}
	if i > 0 && words[i-1].Kind == TokPunct && (words[i-1].Text == "@" || words[i-1].Text == ".") {
		return ""
	}
	return strings.ToUpper(t.Text)
}

func scanStatement(words []Token, add func(kind, why string)) {
	first, firstIdx := "", -1
	for i := range words {
		if words[i].Kind == TokPunct && words[i].Text == "(" {
			continue
		}
		first, firstIdx = keyword(words, i), i
		break
	}
	_ = firstIdx

	next := func(i int) string {
		if i+1 < len(words) {
			if w := keyword(words, i+1); w != "" {
				return w
			}
			return words[i+1].Text
		}
		return ""
	}
	prev := func(i int) string {
		if i > 0 {
			return keyword(words, i-1)
		}
		return ""
	}

	hasWhere, deletes, updates := false, false, false
	for i := range words {
		w := keyword(words, i)
		if w == "" {
			continue
		}
		isFunc := functionWords[w] && next(i) == "("
		switch {
		case w == "WHERE":
			hasWhere = true
		case w == "UPDATE" && (prev(i) == "FOR" || prev(i) == "KEY"):
			add(Write, "FOR UPDATE / ON DUPLICATE KEY UPDATE")
		case w == "SHARE" && prev(i) == "FOR":
			add(Write, "FOR SHARE")
		case writeWords[w] && !isFunc:
			add(Write, w)
			if w == "DELETE" {
				deletes = true
			}
			if w == "UPDATE" {
				updates = true
			}
		case ddlWords[w] && !isFunc:
			add(DDL, w)
		case w == "INTO" && (next(i) == "OUTFILE" || next(i) == "DUMPFILE"):
			add(WritesFile, "INTO "+next(i))
		}
	}
	if (deletes || updates) && !hasWhere {
		add(NoWhere, "UPDATE/DELETE without WHERE")
	}

	switch {
	case txnFirst[first]:
		add(TransactionMode, first)
	case first == "SET":
		for i := range words {
			// Variable names count however they are written: bare,
			// @@session.qualified or `quoted`.
			w := ""
			if words[i].Kind == TokWord || words[i].Kind == TokQuotedIdent {
				w = strings.ToUpper(strings.Trim(words[i].Text, "`"))
			}
			if w == "TRANSACTION" || txnVariables[w] {
				add(TransactionMode, "SET "+w)
			}
			if w == "SQL_MODE" {
				add(SessionChange, "SET sql_mode")
				add(Unparseable, "changes sql_mode: later statements may lex differently")
			}
		}
		add(SessionChange, "SET")
	case sessionFirst[first]:
		add(SessionChange, first)
	}
}
