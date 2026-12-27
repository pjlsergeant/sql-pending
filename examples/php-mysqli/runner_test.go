package phpmysqli

import (
	"bytes"
	"encoding/base64"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/transport"
	"github.com/pjlsergeant/sql-pending/internal/transport/execplugin"
)

// echoHook is a credentials hook that prints the SQL the runner is about to
// use (after its hash check) and stops.
const echoHook = "<?php\nfunction sqlp_credentials(array $params): array\n{\n    fwrite(STDOUT, 'ECHO:' . base64_encode($GLOBALS['sqlpSql']));\n    exit(0);\n}\n"

func needPHP(t testing.TB) {
	if _, err := exec.LookPath("php"); err != nil {
		t.Skip("php not installed")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
}

func hookFile(t testing.TB) string {
	f := filepath.Join(t.TempDir(), "hook.php")
	if err := os.WriteFile(f, []byte(echoHook), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func request(t testing.TB, sql string) []byte {
	r, err := execplugin.New("t", map[string]any{"command": []any{"x"}, "params": map[string]any{"a": "b"}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.(*execplugin.Runner).BuildRequest(transport.Request{SQL: sql, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// both runs the runner on sql directly (request on stdin) and through
// pipe-php (request embedded), and returns the SQL each one saw.
func both(t testing.TB, hook, sql string) [2]string {
	abs, _ := filepath.Abs(".")
	cmds := [2]*exec.Cmd{
		exec.Command("php", "-d", "auto_prepend_file="+hook, filepath.Join(abs, "runner.php")),
		exec.Command(filepath.Join(abs, "pipe-php"), "--with", hook, "php"),
	}
	var got [2]string
	for i, cmd := range cmds {
		cmd.Stdin = bytes.NewReader(request(t, sql))
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("mode %d failed for SQL %q: %v\nstderr: %s\nstdout: %s", i, sql, err, stderr.String(), stdout.String())
		}
		out := stdout.String()
		if !strings.HasPrefix(out, "ECHO:") {
			t.Fatalf("mode %d, SQL %q: no echo; stdout %q stderr %q", i, sql, out, stderr.String())
		}
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(out, "ECHO:"))
		if err != nil {
			t.Fatal(err)
		}
		got[i] = string(b)
	}
	return got
}

var nasty = []string{
	"'", `"`, "`", `\`, `\\`, "$", "${x}", "{$x}", "$sqlpSql", "<<<", "<<<'X'", "SQL_", "?>", "<?php", "<?", "*/", "/*",
	"\x00", "\n", "\r", "\r\n", "\t", " ", ";", "--", "#", "|", "\xff", "é", "\u202e", "\\n", "%s", "%", "__halt_compiler();", "exit;",
}

func check(t testing.TB, hook, sql string) {
	sql = strings.ToValidUTF8(sql, "\uFFFD") // requests are UTF-8: JSON carries nothing else
	want := sql
	for i, got := range both(t, hook, sql) {
		if got != want {
			t.Fatalf("mode %d changed the SQL in transit:\n sent %q\n  got %q", i, want, got)
		}
	}
}

func TestSQLArrivesExactly(t *testing.T) {
	needPHP(t)
	hook := hookFile(t)
	seeds := []string{"SELECT 1", "SELECT 1\n", "\nSELECT 1", "SELECT '\\'; ?> <?php echo 1;'", "   "}
	for _, s := range nasty {
		seeds = append(seeds, "SELECT '"+s+"'", s+"\n")
	}
	for _, sql := range seeds {
		check(t, hook, sql)
	}
}

func TestSQLArrivesExactlyRandom(t *testing.T) {
	needPHP(t)
	hook := hookFile(t)
	rng := rand.New(rand.NewPCG(1, 2))
	n := 100
	if testing.Short() {
		n = 10
	}
	for range n {
		var b strings.Builder
		for k := rng.IntN(12); k >= 0; k-- {
			b.WriteString(nasty[rng.IntN(len(nasty))])
		}
		check(t, hook, b.String())
	}
}

// A tampered request is refused before anything else happens.
func TestHashMismatchAborts(t *testing.T) {
	needPHP(t)
	req := bytes.Replace(request(t, "SELECT 1"), []byte("SELECT 1"), []byte("SELECT 2"), 1)
	cmd := exec.Command("php", "runner.php")
	cmd.Stdin = bytes.NewReader(req)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errorsAs(err, &ee) || ee.ExitCode() != 4 || !strings.Contains(stderr.String(), "SQLP-ABORTED") {
		t.Fatalf("err %v stderr %s", err, stderr.String())
	}
}

func errorsAs(err error, target **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError)
	if ok {
		*target = e
	}
	return ok
}

// A hook that prints and then aborts leaves stdout empty: its output is
// neither results nor something to show anyone.
func TestHookOutputNeverEscapes(t *testing.T) {
	needPHP(t)
	hook := filepath.Join(t.TempDir(), "hook.php")
	os.WriteFile(hook, []byte("<?php\nfunction sqlp_credentials(array $params): array\n{\n    echo 'password=hunter2';\n    sqlpAbort('transport_error', 'no credentials');\n}\n"), 0o600)
	cmd := exec.Command("php", "-d", "auto_prepend_file="+hook, "runner.php")
	cmd.Stdin = bytes.NewReader(request(t, "SELECT 1"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errorsAs(err, &ee) || ee.ExitCode() != 4 || stdout.Len() != 0 || strings.Contains(stderr.String(), "hunter2") {
		t.Fatalf("err %v stdout %q stderr %q", err, stdout.String(), stderr.String())
	}
}

func TestRunnerLints(t *testing.T) {
	needPHP(t)
	if out, err := exec.Command("php", "-l", "runner.php").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
