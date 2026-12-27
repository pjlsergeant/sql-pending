package sqlscan

import (
	"reflect"
	"strings"
	"testing"
)

func TestBadges(t *testing.T) {
	cases := []struct {
		sql  string
		want []string
	}{
		{"SELECT 1", nil},
		{"SELECT 1;", nil},
		{"SELECT REPLACE(name, 'a', 'b'), INSERT('abc', 1, 1, 'x'), TRUNCATE(1.5, 0) FROM t", nil},
		{"SELECT 'DELETE FROM users; DROP TABLE x'", nil},
		{"SELECT `update`, `delete` FROM t", nil},
		{"SELECT t.update, @delete FROM t", nil},
		{"SELECT 1 -- DELETE FROM t\n", nil},
		{"SELECT 1 /* DROP TABLE t */", nil},
		{"SELECT * FROM t WHERE note = 'x\\'; DELETE FROM t; -- '", nil}, // backslash-escaped quote
		{"UPDATE carts SET total = 0 WHERE id = 1", []string{Write}},
		{"UPDATE carts SET total = 0", []string{Write, NoWhere}},
		{"delete from t", []string{Write, NoWhere}},
		{"INSERT INTO t VALUES (1)", []string{Write}},
		{"REPLACE INTO t VALUES (1)", []string{Write}},
		{"INSERT INTO t VALUES (1) ON DUPLICATE KEY UPDATE a = 1", []string{Write}},
		{"WITH x AS (SELECT id FROM t) DELETE FROM t WHERE id IN (SELECT id FROM x)", []string{Write}},
		{"SELECT * FROM t WHERE id = 1 FOR UPDATE", []string{Write}},
		{"SELECT * FROM t FOR SHARE", []string{Write}},
		{"CALL proc()", []string{Write}},
		{"CREATE TABLE t (a INT)", []string{DDL}},
		{"TRUNCATE TABLE t", []string{DDL}},
		{"DROP TABLE t", []string{DDL}},
		{"GRANT ALL ON *.* TO x", []string{DDL}},
		{"SELECT 1; SELECT 2", []string{MultipleStatements}},
		{"SELECT 1;\n\nSELECT 2;\n", []string{MultipleStatements}},
		{"SELECT 1 /*! ; DELETE FROM t */", []string{MultipleStatements, ExecutableComment, Write, NoWhere}},
		{"/*!50000 DROP TABLE t */", []string{ExecutableComment, DDL}},
		{"/*M! DROP TABLE t */", []string{ExecutableComment, DDL}},
		{"SELECT 1 /*M!100100 ; DELETE FROM t */", []string{MultipleStatements, ExecutableComment, Write, NoWhere}},
		{"SELECT * FROM t INTO OUTFILE '/tmp/x'", []string{WritesFile}},
		{"SET @x = 1", []string{SessionChange}},
		{"USE other_db", []string{SessionChange}},
		{"START TRANSACTION", []string{TransactionMode}},
		{"BEGIN", []string{TransactionMode}},
		{"COMMIT", []string{TransactionMode}},
		{"SET SESSION TRANSACTION READ WRITE", []string{TransactionMode, SessionChange}},
		{"SET SESSION transaction_read_only = 0", []string{TransactionMode, SessionChange}},
		{"SET SESSION sql_mode = 'NO_BACKSLASH_ESCAPES'", []string{SessionChange, Unparseable}},
		{"SET @@session.sql_mode = 'NO_BACKSLASH_ESCAPES'", []string{SessionChange, Unparseable}},
		{"SET @@session.`sql_mode` = ''", []string{SessionChange, Unparseable}},
		{"SET @@session.transaction_read_only = 0", []string{TransactionMode, SessionChange}},
		{"SET @@SESSION.tx_read_only = 0", []string{TransactionMode, SessionChange}},
		{"SELECT 'unterminated", []string{Unparseable}},
		{"SELECT 1 /* unterminated", []string{Unparseable}},
		{"/*! SELECT 'x */", []string{ExecutableComment, Unparseable}},
	}
	for _, c := range cases {
		got := Analyze(c.sql).Badges
		if !reflect.DeepEqual(got, c.want) && !(len(got) == 0 && len(c.want) == 0) {
			t.Errorf("Analyze(%q)\n got %v\nwant %v", c.sql, got, c.want)
		}
	}
}

func TestStatementCountAndLabels(t *testing.T) {
	a := Analyze("SELECT 1; SELECT 2; SELECT 3;")
	if a.Statements != 3 || a.Label(MultipleStatements) != "MULTIPLE STATEMENTS (3)" {
		t.Fatalf("%d %s", a.Statements, a.Label(MultipleStatements))
	}
	if Analyze("-- nothing\n").Statements != 0 {
		t.Fatal("comment-only SQL counted as a statement")
	}
}

func TestPolicies(t *testing.T) {
	cases := []struct {
		sql     string
		strong  bool
		refusal string
	}{
		{"SELECT 1", false, ""},
		{"SELECT 1; SELECT 2", false, ""},
		{"SET @a = 1; SELECT @a", false, ""},
		{"UPDATE t SET a = 1 WHERE b = 2", true, Write},
		{"DROP TABLE t", true, DDL},
		{"SELECT * FROM t INTO DUMPFILE '/x'", false, WritesFile},
		{"COMMIT; SELECT 1", false, TransactionMode},
		{"SELECT 'x", true, Unparseable},
		{"/*! SELECT 1 */", true, ""},
	}
	for _, c := range cases {
		a := Analyze(c.sql)
		if a.NeedsStrongConfirm() != c.strong || a.ReadOnlyRefusal() != c.refusal {
			t.Errorf("%q: strong=%v refusal=%q; want %v %q (badges %v)", c.sql, a.NeedsStrongConfirm(), a.ReadOnlyRefusal(), c.strong, c.refusal, a.Badges)
		}
	}
}

func TestTokenizerEdgeCases(t *testing.T) {
	for _, s := range []string{
		"SELECT 'a''b', \"c\\\"d\", `e``f` -- x\n# y\n/* z */ 1.5e3;",
		"SELECT\t@@version, @a, N'x', X'ff', _utf8mb4'é'",
	} {
		toks, err := Tokenize(s)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, tk := range toks {
			b.WriteString(tk.Text)
		}
		if b.String() != s {
			t.Fatalf("round trip: got %q want %q", b.String(), s)
		}
	}
	// "--" needs whitespace after it to start a comment.
	if a := Analyze("SELECT 5--1; DELETE FROM t"); !a.Has(Write) {
		t.Fatal("5--1 was treated as a comment")
	}
}

func TestAByteOrderMarkHidesNothing(t *testing.T) {
	// SQLite skips one, so the keyword after it is a keyword.
	an := Analyze("\uFEFFDELETE FROM t")
	got := strings.Join(an.Badges, ",")
	if !strings.Contains(got, "WRITE") || !strings.Contains(got, "NO WHERE") || !an.NeedsStrongConfirm() {
		t.Fatalf("%q", got)
	}
}
