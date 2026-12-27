package sqlite

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/transport"
	"github.com/pjlsergeant/sql-pending/internal/transport/execplugin"
)

type sink struct {
	mu   sync.Mutex
	rows []string
}

// lastAffected is the affected-row counts of the last run.
var lastAffected []int64

func (s *sink) add(v ...transport.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var parts []string
	for _, x := range v {
		if x.Null {
			x.S = "NULL"
		}
		parts = append(parts, x.S)
	}
	s.rows = append(s.rows, strings.Join(parts, "|"))
	return nil
}
func (s *sink) ResultSet(c []transport.Value) error { return s.add(c...) }
func (s *sink) Row(v []transport.Value) error       { return s.add(v...) }
func (s *sink) Affected(n int64) error              { lastAffected = append(lastAffected, n); return nil }

type fixture struct {
	t    *testing.T
	db   string
	want transport.Destination
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if exec.Command("python3", "-c", "import sqlite3, sys; sys.exit(sys.version_info < (3, 11))").Run() != nil {
		t.Skip("python3 3.11+ with sqlite3 not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: filepath.Join(dir, "a b?.db")}
	script := `import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.executescript("CREATE TABLE t (id INTEGER, v); INSERT INTO t VALUES (1, 'one'), (2, NULL), (3, x'ff'), (4, 1.5)")`
	if b, err := exec.Command("python3", "-c", script, f.db).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	host, _ := os.Hostname()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f.want = transport.Destination{Host: host, Port: 1, User: u.Username, Schema: f.db}
	return f
}

func (f *fixture) run(sql string, readOnly bool, timeout time.Duration) (transport.Outcome, []string) {
	f.t.Helper()
	abs, _ := filepath.Abs("runner.py")
	r, err := execplugin.New("t", map[string]any{"command": []any{"python3", abs}, "params": map[string]any{"database": f.db}})
	if err != nil {
		f.t.Fatal(err)
	}
	s := &sink{}
	lastAffected = nil
	x, err := r.Start(transport.Request{SQL: sql, Timeout: timeout, ReadOnly: readOnly, Expect: f.want}, s)
	if err != nil {
		f.t.Fatal(err)
	}
	select {
	case o := <-x.Done():
		return o, s.rows
	case <-time.After(20 * time.Second):
		x.Kill()
		f.t.Fatal("never finished")
		panic("unreachable")
	}
}

func (f *fixture) count() string {
	f.t.Helper()
	_, rows := f.run("SELECT count(*) FROM t", true, 5*time.Second)
	if len(rows) != 2 {
		f.t.Fatalf("t is gone: %q", rows)
	}
	return rows[1]
}

func TestReadsAndWrites(t *testing.T) {
	f := setup(t)
	o, rows := f.run("SELECT id, v FROM t ORDER BY id; -- done;\n", true, 5*time.Second)
	if o.Status != transport.StatusOK || !o.ReadOnly || *o.Destination != f.want || strings.Join(rows, ",") != "id|v,1|one,2|NULL,3|\xff,4|1.5" {
		t.Fatalf("%+v %q", o, rows)
	}
	o, _ = f.run("CREATE TABLE log (x); CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (1); INSERT INTO log VALUES (2); END; INSERT INTO t VALUES (5, 'a;b')", false, 5*time.Second)
	if o.Status != transport.StatusOK || f.count() != "5" {
		t.Fatalf("%+v", o)
	}
}

func TestReadOnlyHolds(t *testing.T) {
	f := setup(t)
	for _, sql := range []string{"DELETE FROM t", "PRAGMA query_only = OFF", "WITH x AS (SELECT 1) DELETE FROM t"} {
		if o, _ := f.run(sql, true, 5*time.Second); o.Status != transport.StatusError || o.Executed != transport.ExecNone {
			t.Errorf("%s: %+v", sql, o)
		}
	}
	if f.count() != "4" {
		t.Fatal("rows changed")
	}
}

func TestOtherFilesAndPragmasAreRefused(t *testing.T) {
	f := setup(t)
	other := filepath.Join(filepath.Dir(f.db), "other.db")
	for _, sql := range []string{"ATTACH '" + other + "' AS o", "VACUUM INTO '" + other + "'", "PRAGMA user_version = 7", "PRAGMA writable_schema = ON"} {
		if o, _ := f.run(sql, false, 5*time.Second); o.Status != transport.StatusError {
			t.Errorf("%s: %+v", sql, o)
		}
	}
	if _, err := os.Stat(other); err == nil {
		t.Fatal("another file was created")
	}
	if o, _ := f.run("PRAGMA table_info(t)", true, 5*time.Second); o.Status != transport.StatusOK {
		t.Fatalf("%+v", o)
	}
}

// Each hides a DROP from a scanner that reads SQL as MySQL does.
func TestSQLThatLexesDifferentlyIsNotRun(t *testing.T) {
	f := setup(t)
	for _, sql := range []string{
		`SELECT '\'; DROP TABLE t; --'`,
		`SELECT "\"; DROP TABLE t; --"`,
		"SELECT 1 --'\n; DROP TABLE t --'",
		`SELECT 1 AS [']; DROP TABLE t; --']`,
		"SELECT 1 # '\n; DROP TABLE t",
		"SELECT 1 /*! ; */; DROP TABLE t",
	} {
		if o, _ := f.run(sql, false, 5*time.Second); o.Certainty != transport.NotSent {
			t.Errorf("%s: %+v", sql, o)
		}
	}
	if f.count() != "4" {
		t.Fatal("rows changed")
	}
}

func TestAWriteBehindWithCountsItsRows(t *testing.T) {
	f := setup(t)
	f.run("CREATE TABLE log (x); CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES (1); END", false, 5*time.Second)
	f.run("WITH a(x) AS (VALUES (7), (8)) INSERT INTO t SELECT x, 'w' FROM a; CREATE TABLE u (b)", false, 5*time.Second)
	if fmt.Sprint(lastAffected) != "[2 0]" {
		t.Fatalf("affected: %v", lastAffected)
	}
}

func TestAFailedStatementThatChangedRowsIsNotNone(t *testing.T) {
	f := setup(t)
	f.run("CREATE UNIQUE INDEX u ON t (id)", false, 5*time.Second)
	o, _ := f.run("INSERT OR FAIL INTO t VALUES (7, 'a'), (7, 'b')", false, 5*time.Second)
	if o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "may stand") || f.count() != "5" {
		t.Fatalf("%+v, %s rows", o, f.count())
	}
	if o, _ := f.run("INSERT INTO t VALUES (8, 'a'), (8, 'b')", false, 5*time.Second); o.Executed != transport.ExecNone {
		t.Fatalf("%+v", o)
	}
}

func TestErrorsAndTimeout(t *testing.T) {
	f := setup(t)
	o, _ := f.run("INSERT INTO t VALUES (9, 9); SELECT * FROM nope; DELETE FROM t", false, 5*time.Second)
	if o.Status != transport.StatusError || o.Executed != transport.ExecPartial || f.count() != "5" {
		t.Fatalf("%+v", o)
	}
	o, _ = f.run("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c", true, time.Second)
	if o.Status != transport.StatusTimeout || o.Duration > 5*time.Second {
		t.Fatalf("%+v", o)
	}
	f.want.Schema = "/elsewhere.db"
	if o, _ := f.run("DELETE FROM t", false, 5*time.Second); o.FailureCode != transport.FailDestinationMismatch || o.Certainty != transport.NotSent {
		t.Fatalf("%+v", o)
	}
	f.db += ".missing"
	if o, _ := f.run("SELECT 1", false, 5*time.Second); o.Certainty != transport.NotSent {
		t.Fatalf("%+v", o)
	}
}
