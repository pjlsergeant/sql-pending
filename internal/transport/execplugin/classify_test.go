package execplugin

import (
	"strings"
	"testing"

	"github.com/pjlsergeant/sql-pending/internal/transport"
)

func feed(t *testing.T, stderr string) *state { return feedBoth(t, stderr, "") }

// feedBoth reads a run's stderr and stdout as the transport would.
func feedBoth(t *testing.T, stderr, stdout string) *state {
	t.Helper()
	st := &state{}
	st.readStderr(strings.NewReader(stderr), func(string) {})
	st.out = readStdout(strings.NewReader(stdout), &memSink{}, func(err error) { st.setStdoutErr(err) })
	return st
}

// oneAffected is stdout for one statement that returned no result set.
const oneAffected = `{"type":"affected","rows":1}` + "\n"

func TestClassifyCertainty(t *testing.T) {
	cases := []struct {
		name      string
		stderr    string
		exit      int
		cancelled bool
		killed    bool
		certainty string
		code      string
		status    string
	}{
		{"ssh auth failed", "db-host: Permission denied (publickey).\n", 255, false, false, transport.NotSent, transport.FailTransport, transport.StatusFailed},
		{"ssh connect timed out", "ssh: connect to host db-host port 22: Connection timed out\n", 255, false, false, transport.NotSent, transport.FailTransport, transport.StatusFailed},
		{"ssh unresolvable", "ssh: Could not resolve hostname db-host: Name or service not known\n", 255, false, false, transport.NotSent, transport.FailTransport, transport.StatusFailed},
		{"established connection timed out", "Read from remote host db-host: Operation timed out\n", 255, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"established connection reset", "Connection to db-host closed by remote host.\n", 255, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"docker container gone", "Error response from daemon: No such container: app-php\n", 1, false, false, transport.NotSent, transport.FailTransport, transport.StatusFailed},
		{"agent refused one key, then lost contact", "sign_and_send_pubkey: signing failed: agent refused operation\nConnection to db-host closed by remote host.\n", 255, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"auth line but the script was seen", "SQLP-DEST {\"host\":\"h\",\"port\":1,\"user\":\"u\",\"schema\":\"s\"}\nPermission denied (publickey).\n", 255, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"auth line but cancelled", "Permission denied (publickey).\n", 255, true, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"auth line, wrong exit", "Permission denied (publickey).\n", 2, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"clean abort", "SQLP-HELLO\nSQLP-ABORTED {\"code\":\"destination_mismatch\",\"message\":\"x\"}\n", 4, false, false, transport.NotSent, transport.FailDestinationMismatch, transport.StatusFailed},
		{"abort after sending is not trusted", "SQLP-HELLO\nSQLP-SENDING\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"abort with wrong exit", "SQLP-HELLO\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 255, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"lost database connection", "SQLP-HELLO\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"unknown\",\"code\":2013,\"message\":\"Lost connection\"}\n", 5, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"sql error", "SQLP-HELLO\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"sql\",\"code\":1146,\"message\":\"no table\",\"statement\":1,\"executed\":\"partial\"}\n", 2, false, false, transport.Completed, "", transport.StatusError},
		{"done", "SQLP-HELLO\nSQLP-SENDING\nSQLP-DONE {\"statements\":1,\"executed\":\"all\"}\n", 0, false, false, transport.Completed, "", transport.StatusOK},
		{"silent death after sending", "SQLP-HELLO\nSQLP-SENDING\n", 137, false, false, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
		{"killed before contact", "", -1, false, true, transport.MayHaveRun, transport.FailOutcomeUnknown, transport.StatusFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stdout := ""
			if c.name == "sql error" || c.name == "done" {
				stdout = oneAffected
			}
			o := feedBoth(t, c.stderr, stdout).classify(c.exit, c.cancelled, c.killed, true)
			if o.Certainty != c.certainty || o.FailureCode != c.code || o.Status != c.status {
				t.Fatalf("got %s/%s/%s (%s); want %s/%s/%s", o.Status, o.Certainty, o.FailureCode, o.Message, c.status, c.certainty, c.code)
			}
		})
	}
}

func TestConnectFailureNeedsOptIn(t *testing.T) {
	o := feed(t, "ssh: connect to host db-host port 22: Connection refused\n").classify(255, false, false, false)
	if o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "can't be established") || strings.Contains(o.Message, "before the plugin started") {
		t.Fatalf("%+v", o)
	}
}

// Protocol lines are evidence only when they are well formed.
func TestMalformedProtocolLinesAreNotEvidence(t *testing.T) {
	cases := map[string]struct {
		stderr string
		exit   int
	}{
		"abort null":          {"SQLP-HELLO\nSQLP-ABORTED null\n", 4},
		"abort empty":         {"SQLP-HELLO\nSQLP-ABORTED {}\n", 4},
		"abort unknown code":  {"SQLP-HELLO\nSQLP-ABORTED {\"code\":\"nope\",\"message\":\"x\"}\n", 4},
		"abort no message":    {"SQLP-HELLO\nSQLP-ABORTED {\"code\":\"transport_error\"}\n", 4},
		"abort not json":      {"SQLP-HELLO\nSQLP-ABORTED oops\n", 4},
		"done null":           {"SQLP-HELLO\nSQLP-SENDING\nSQLP-DONE null\n", 0},
		"done empty":          {"SQLP-HELLO\nSQLP-SENDING\nSQLP-DONE {}\n", 0},
		"error bad kind":      {"SQLP-HELLO\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"oops\",\"message\":\"x\"}\n", 2},
		"error no executed":   {"SQLP-HELLO\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"sql\",\"code\":1,\"message\":\"x\"}\n", 2},
		"good done, bad dest": {"SQLP-HELLO\nSQLP-DEST null\nSQLP-SENDING\nSQLP-DONE {\"statements\":1,\"executed\":\"all\"}\n", 0},
		"good abort, bad err": {"SQLP-HELLO\nSQLP-ERROR []\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"session empty":       {"SQLP-HELLO\nSQLP-SESSION {}\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"dest empty":          {"SQLP-HELLO\nSQLP-DEST {}\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"dest port string":    {"SQLP-HELLO\nSQLP-DEST {\"host\":\"h\",\"port\":\"1\",\"user\":\"u\",\"schema\":\"s\"}\nSQLP-SENDING\nSQLP-DONE {\"statements\":1,\"executed\":\"all\"}\n", 0},
		"done no statements":  {"SQLP-HELLO\nSQLP-SENDING\nSQLP-DONE {\"executed\":\"all\"}\n", 0},
		"error no code":       {"SQLP-HELLO\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"sql\",\"message\":\"x\",\"executed\":\"none\"}\n", 2},
		"unknown command":     {"SQLP-HELLO\nSQLP-SENDNG\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"hello with text":     {"SQLP-HELLO junk\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"hello with space":    {"SQLP-HELLO \nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\n", 4},
		"sending with text":   {"SQLP-HELLO\nSQLP-SENDING junk\nSQLP-DONE {\"statements\":0,\"executed\":\"all\"}\n", 0},
		"cut protocol line":   {"SQLP-HELLO\nSQLP-SENDING\nSQLP-DONE {\"statements\":1,\"executed\":\"all\",\"pad\":\"" + strings.Repeat("x", 70<<10) + "\"}\n", 0},
	}
	for name, c := range cases {
		o := feed(t, c.stderr).classify(c.exit, false, false, true)
		if o.Certainty != transport.MayHaveRun || o.Status != transport.StatusFailed || !strings.Contains(o.Message, "malformed") {
			t.Errorf("%s: %+v", name, o)
		}
	}
}

func TestWellFormedLinesStillWork(t *testing.T) {
	o := feed(t, "SQLP-HELLO\nSQLP-DEST {\"host\":\"h\",\"port\":1,\"user\":\"u\",\"schema\":\"\"}\nSQLP-SESSION {\"read_only\":true,\"version\":\"x\"}\nSQLP-SENDING\nSQLP-ERROR {\"kind\":\"timeout\",\"code\":0,\"message\":\"m\",\"statement\":0,\"executed\":\"none\"}\n").classify(3, false, false, false)
	if o.Status != transport.StatusTimeout || !o.ReadOnly || o.Destination == nil || o.Destination.Port != 1 {
		t.Fatalf("%+v", o)
	}
}

func TestLongStderrLineDoesNotStopReading(t *testing.T) {
	st := feed(t, strings.Repeat("x", 1<<20)+"\nSQLP-HELLO\nSQLP-SENDING\nSQLP-DONE {\"statements\":1,\"executed\":\"all\"}\n")
	if !st.hello || st.done == nil {
		t.Fatal("stopped reading after a long line")
	}
}

type failingSink struct{ calls int }

func (f *failingSink) ResultSet([]transport.Value) error { f.calls++; return nil }
func (f *failingSink) Row([]transport.Value) error       { f.calls++; return errFull }
func (f *failingSink) Affected(int64) error              { return nil }

var errFull = &fullErr{}

type fullErr struct{}

func (*fullErr) Error() string { return "disk full" }

func TestStoreFailureFailsFastThenDrains(t *testing.T) {
	in := `{"type":"result","columns":["a"]}` + "\n" + strings.Repeat(`{"type":"row","values":["1"]}`+"\n", 1000)
	sink := &failingSink{}
	var failed []error
	readStdout(strings.NewReader(in), sink, func(err error) { failed = append(failed, err) })
	if len(failed) != 1 || sink.calls != 2 {
		t.Fatalf("fail called %d times, sink %d calls", len(failed), sink.calls)
	}
}

func TestLogCapIsExactAndMarked(t *testing.T) {
	line := strings.Repeat("y", 60<<10)
	st := feed(t, strings.Repeat(line+"\n", 40)+strings.Repeat("z", 100<<10)+"\n")
	if st.log.Len() > MaxLog || !strings.HasSuffix(st.log.String(), logCutMarker) {
		t.Fatalf("log %d bytes, marked %v", st.log.Len(), strings.HasSuffix(st.log.String(), logCutMarker))
	}
	st = feed(t, strings.Repeat("z", 100<<10)+"\nSQLP-HELLO\n")
	if !strings.Contains(st.log.String(), "[line cut at 64 KB]") {
		t.Fatal("a cut line was not marked")
	}
}

func TestExactly64KBLineIsNotMarkedCut(t *testing.T) {
	st := feed(t, strings.Repeat("y", 64<<10)+"\nSQLP-HELLO\n")
	if strings.Contains(st.log.String(), "[line cut") || !st.hello {
		t.Fatal("a whole 64 KB line was marked as cut")
	}
}

const (
	hello    = "SQLP-HELLO\n"
	dest     = `SQLP-DEST {"host":"h","port":1,"user":"u","schema":"s"}` + "\n"
	sending  = "SQLP-SENDING\n"
	abortTx  = `SQLP-ABORTED {"code":"transport_error","message":"x"}` + "\n"
	doneOne  = `SQLP-DONE {"statements":1,"executed":"all"}` + "\n"
	doneZero = `SQLP-DONE {"statements":0,"executed":"all"}` + "\n"
	sshFail  = "ssh: connect to host db-host port 22: Connection refused\n"
)

// "Not sent" never survives evidence that something ran, and stderr can't
// rewrite its own story.
func TestContradictionsAreMayHaveRun(t *testing.T) {
	cases := map[string]struct {
		stderr, stdout string
		exit           int
	}{
		"done then abort":            {hello + sending + doneOne + abortTx, oneAffected, 4},
		"done before sending, abort": {hello + doneZero + abortTx, "", 4},
		"results then abort":         {hello + abortTx, oneAffected, 4},
		"results then ssh failure":   {sshFail, oneAffected, 255},
		"abort after sending":        {hello + sending + abortTx, "", 4},
		"second dest":                {hello + dest + `SQLP-DEST {"host":"x","port":2,"user":"u","schema":"s"}` + "\n" + sending + doneOne, oneAffected, 0},
		"dest after sending":         {hello + sending + dest + doneOne, oneAffected, 0},
		"session flips":              {hello + `SQLP-SESSION {"read_only":false}` + "\n" + `SQLP-SESSION {"read_only":true}` + "\n" + sending + doneOne, oneAffected, 0},
		"no hello":                   {dest + sending + doneOne, oneAffected, 0},
		"second hello":               {hello + hello + sending + doneOne, oneAffected, 0},
		"two terminals":              {hello + sending + doneOne + doneOne, oneAffected, 0},
		"results without sending":    {hello + dest + doneZero, oneAffected, 0},
		"done count too high":        {hello + sending + `SQLP-DONE {"statements":2,"executed":"all"}` + "\n", oneAffected, 0},
		"error count mismatch":       {hello + sending + `SQLP-ERROR {"kind":"sql","code":1,"message":"m","statement":2,"executed":"partial"}` + "\n", oneAffected, 2},
		"dest duplicate key":         {hello + `SQLP-DEST {"host":"x","port":1,"user":"u","schema":"s","host":"h"}` + "\n" + sending + doneOne, oneAffected, 0},
		"dest trailing data":         {hello + `SQLP-DEST {"host":"h","port":1,"user":"u","schema":"s"} {}` + "\n" + sending + doneOne, oneAffected, 0},
		"all but set unfinished":     {hello + sending + `SQLP-ERROR {"kind":"timeout","code":1317,"message":"m","statement":0,"executed":"all"}` + "\n", `{"type":"result","columns":["id"]}` + "\n" + `{"type":"row","values":["1"]}` + "\n", 3},
		"error none but ran":         {hello + sending + `SQLP-ERROR {"kind":"sql","code":1,"message":"m","statement":1,"executed":"none"}` + "\n", oneAffected, 2},
	}
	for name, c := range cases {
		o := feedBoth(t, c.stderr, c.stdout).classify(c.exit, false, false, true)
		if o.Certainty != transport.MayHaveRun || o.Status != transport.StatusFailed {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// The same pieces in a sane order still work.
	o := feedBoth(t, hello+dest+`SQLP-SESSION {"read_only":true}`+"\n"+sending+"SQLP-WARN w\n"+doneOne+"SQLP-WARN late\n", oneAffected).classify(0, false, false, true)
	if o.Status != transport.StatusOK || !o.ReadOnly || o.Destination.Port != 1 || len(o.Warnings) != 2 {
		t.Fatalf("%+v", o)
	}
}

func TestResultStreamIsChecked(t *testing.T) {
	r := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	const (
		res  = `{"type":"result","columns":["id"]}`
		row  = `{"type":"row","values":["1"]}`
		end1 = `{"type":"result_end","rows":1}`
	)
	bad := map[string]string{
		"row after result_end":   r(res, row, end1, row),
		"row too wide":           r(res, `{"type":"row","values":["1","2"]}`),
		"row without values":     r(res, `{"type":"row"}`),
		"result without columns": r(`{"type":"result"}`),
		"result inside result":   r(res, res),
		"wrong result_end count": r(res, row, `{"type":"result_end","rows":2}`),
		"result_end alone":       r(end1),
		"affected inside set":    r(res, `{"type":"affected","rows":1}`),
		"affected no count":      r(`{"type":"affected"}`),
	}
	for name, stdout := range bad {
		o := feedBoth(t, hello+sending+doneOne, stdout).classify(0, false, false, true)
		if o.Certainty != transport.MayHaveRun {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// A set cut off by an error is fine, if the error says so; not with DONE.
	if o := feedBoth(t, hello+sending+doneOne, r(res, row)).classify(0, false, false, true); o.Certainty != transport.MayHaveRun {
		t.Errorf("open set with DONE: %+v", o)
	}
	o := feedBoth(t, hello+sending+`SQLP-ERROR {"kind":"timeout","code":0,"message":"m","statement":0,"executed":"none"}`+"\n", r(res, row)).classify(3, false, false, true)
	if o.Status != transport.StatusTimeout {
		t.Errorf("open set with a timeout: %+v", o)
	}
	o = feedBoth(t, hello+sending+doneOne, r(res, row, end1)).classify(0, false, false, true)
	if o.Status != transport.StatusOK {
		t.Errorf("good set: %+v", o)
	}
}

// Only exactly-spelled keys count: case and Unicode-fold variants are extra
// keys, ignored, and can't overwrite the real one.
func TestKeyVariantsCantOverwrite(t *testing.T) {
	o := feedBoth(t, hello+`SQLP-DEST {"host":"wrong","ho\u017ft":"h","HOST":"h","port":1,"user":"u","schema":"s"}`+"\n"+
		`SQLP-SESSION {"read_only":false,"READ_ONLY":true,"read_onl\u212a":true}`+"\n"+sending+doneOne, oneAffected).classify(0, false, false, true)
	if o.Destination == nil || o.Destination.Host != "wrong" || o.ReadOnly {
		t.Fatalf("%+v", o)
	}
}

func TestResultKeysAreExact(t *testing.T) {
	r := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	// Variants are extra keys, ignored.
	st := &state{}
	sink := &memSink{}
	st.out = readStdout(strings.NewReader(r(`{"type":"result","columns":["a"],"COLUMNS":["b","c"]}`,
		`{"type":"row","values":["expected"],"VALUES":["unexpected"],"valu\u0435s":["x"]}`, `{"type":"result_end","rows":1}`)), sink,
		func(err error) { t.Fatal(err) })
	if len(sink.rows) != 1 || sink.rows[0][0].S != "expected" {
		t.Fatalf("%+v", sink.rows)
	}
	// Repeated keys, and a b64 cell with anything but exactly "b64", are refused.
	for _, line := range []string{
		`{"type":"row","values":["a"],"values":["b"]}`,
		`{"type":"row","values":[{"b64":"YQ==","B64":"Yg=="}]}`,
		`{"type":"row","values":[{"B64":"YQ=="}]}`,
		`{"type":"row","values":[{"b64":"YQ==","b64":"Yg=="}]}`,
		`{"type":"row","values":[1]}`,
		`{"type":"row","values":[{"b64":null}]}`,
		`{"type":"row","values":null}`,
	} {
		var failed error
		readStdout(strings.NewReader(r(`{"type":"result","columns":["a"]}`, line)), &memSink{}, func(err error) { failed = err })
		if failed == nil {
			t.Errorf("accepted %s", line)
		}
	}
}

func TestNullCountsAreRefused(t *testing.T) {
	for _, stdout := range []string{
		`{"type":"affected","rows":null}` + "\n",
		`{"type":"result","columns":["a"]}` + "\n" + `{"type":"result_end","rows":null}` + "\n",
		`{"type":null}` + "\n",
	} {
		var failed error
		readStdout(strings.NewReader(stdout), &memSink{}, func(err error) { failed = err })
		if failed == nil {
			t.Errorf("accepted %q", stdout)
		}
	}
}

func TestErrorNeedsItsExitStatus(t *testing.T) {
	sqlErr := hello + sending + `SQLP-ERROR {"kind":"sql","code":1146,"message":"m","statement":0,"executed":"none"}` + "\n"
	timeout := hello + sending + `SQLP-ERROR {"kind":"timeout","code":3024,"message":"m","statement":0,"executed":"none"}` + "\n"
	for _, c := range []struct {
		stderr string
		exit   int
		want   string
	}{
		{sqlErr, 2, transport.StatusError}, {sqlErr, 255, transport.StatusFailed}, {sqlErr, -1, transport.StatusFailed}, {sqlErr, 3, transport.StatusFailed},
		{timeout, 3, transport.StatusTimeout}, {timeout, 0, transport.StatusFailed}, {timeout, 2, transport.StatusFailed},
	} {
		if o := feed(t, c.stderr).classify(c.exit, false, false, true); o.Status != c.want {
			t.Errorf("exit %d: %+v", c.exit, o)
		}
	}
}

func TestResultTextMustBeExact(t *testing.T) {
	res := `{"type":"result","columns":["a"]}` + "\n"
	for _, row := range []string{
		"{\"type\":\"row\",\"values\":[\"\xff\"]}",
		`{"type":"row","values":["\ud800"]}`,
		`{"type":"row","values":["\udc00x"]}`,
		`{"type":"row","values":["\ud800\u0041"]}`,
	} {
		var failed error
		readStdout(strings.NewReader(res+row+"\n"), &memSink{}, func(err error) { failed = err })
		if failed == nil {
			t.Errorf("accepted %q", row)
		}
	}
	sink := &memSink{}
	readStdout(strings.NewReader(res+`{"type":"row","values":["\ud83d\ude00 \\u0041 \u00e9"],"meta":null}`+"\n"), sink, func(err error) { t.Fatal(err) })
	if len(sink.rows) != 1 || sink.rows[0][0].S != "\U0001F600 \\u0041 \u00e9" {
		t.Fatalf("%+v", sink.rows)
	}
}

func TestWarningsAreBounded(t *testing.T) {
	st := feed(t, hello+strings.Repeat("SQLP-WARN w\n", 1000)+strings.Repeat("noise\n", 1000)+"last\n")
	o := st.classify(1, false, false, true)
	if len(o.Warnings) != MaxWarnings+1 || !strings.Contains(o.Warnings[MaxWarnings], "950 more") || st.lastOther != "last" {
		t.Fatalf("%d warnings, last other %q", len(o.Warnings), st.lastOther)
	}
}

// Noise after an ssh error means the far side said something: no evidence.
func TestNoiseAfterConnectFailureIsNotEvidence(t *testing.T) {
	o := feed(t, sshFail+"remote started\n").classify(255, false, false, true)
	if o.Certainty != transport.MayHaveRun {
		t.Fatalf("%+v", o)
	}
	if o := feed(t, sshFail).classify(255, false, false, true); o.Certainty != transport.NotSent {
		t.Fatalf("%+v", o)
	}
}

func TestStatusTextMustBeExact(t *testing.T) {
	for _, abort := range []string{
		`SQLP-ABORTED {"code":"transport_error","message":"\uD800"}`,
		"SQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"\xff\"}",
	} {
		if o := feed(t, hello+abort+"\n").classify(4, false, false, true); o.Certainty != transport.MayHaveRun {
			t.Errorf("%q: %+v", abort, o)
		}
	}
}

func TestEmptyLastLineIsTheLastLine(t *testing.T) {
	if o := feed(t, sshFail+"\n").classify(255, false, false, true); o.Certainty != transport.MayHaveRun {
		t.Fatalf("%+v", o)
	}
}

func TestOpenSetIsMarkedUnfinished(t *testing.T) {
	o := feedBoth(t, hello+sending+`SQLP-ERROR {"kind":"timeout","code":0,"message":"m","statement":0,"executed":"none"}`+"\n",
		`{"type":"result","columns":["a"]}`+"\n"+`{"type":"row","values":["1"]}`+"\n").classify(3, false, false, true)
	if o.Status != transport.StatusTimeout || !o.Unfinished {
		t.Fatalf("%+v", o)
	}
}

func TestCutLastLineIsNotEvidence(t *testing.T) {
	line := "db-host: Permission denied (publickey)." + strings.Repeat(" ", 64<<10) + "and then something else\n"
	if o := feed(t, line).classify(255, false, false, true); o.Certainty != transport.MayHaveRun {
		t.Fatalf("%+v", o)
	}
}

// Deliberate: a cancel that loses the race to a well-formed completion
// leaves the completion standing (SPEC §12.2).
func TestCancelLosingTheRaceKeepsTheOutcome(t *testing.T) {
	if o := feedBoth(t, hello+dest+sending+doneOne, oneAffected).classify(0, true, false, true); o.Status != transport.StatusOK || o.Certainty != transport.Completed {
		t.Fatalf("%+v", o)
	}
	// Without a well-formed completion it is still "may have run".
	if o := feedBoth(t, hello+dest+sending, oneAffected).classify(-1, true, false, true); o.Certainty != transport.MayHaveRun {
		t.Fatalf("%+v", o)
	}
}

func TestAbortAfterCancelIsCancelled(t *testing.T) {
	abort := func(code string) string {
		return "SQLP-HELLO\nSQLP-ABORTED {\"code\":\"" + code + "\",\"message\":\"x\"}\n"
	}
	for code, want := range map[string]string{
		"transport_error":      transport.FailCancelled,
		"internal_error":       transport.FailCancelled,
		"destination_mismatch": transport.FailDestinationMismatch, // the approver must still see this
	} {
		o := feed(t, abort(code)).classify(4, true, false, false)
		if o.Certainty != transport.NotSent || o.FailureCode != want {
			t.Errorf("%s: %+v", code, o)
		}
	}
}

// ssh may say it closed the connection after the plugin has finished.
func TestOrdinaryTextAfterTheEndIsAllowed(t *testing.T) {
	o := feed(t, "SQLP-HELLO\nSQLP-ABORTED {\"code\":\"transport_error\",\"message\":\"x\"}\nConnection to db closed.\n").classify(4, false, false, false)
	if o.Certainty != transport.NotSent {
		t.Fatalf("%+v", o)
	}
}
