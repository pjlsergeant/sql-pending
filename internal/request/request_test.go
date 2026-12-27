package request

import (
	"encoding/json"
	"strings"
	"testing"
)

func mk(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

func base() map[string]any {
	return map[string]any{"target": "replica-app", "why": "Count orders", "sql": "SELECT 1", "timeout": 30}
}

func with(k string, v any) []byte {
	m := base()
	m[k] = v
	return mk(m)
}

func without(k string) []byte {
	m := base()
	delete(m, k)
	return mk(m)
}

func TestValid(t *testing.T) {
	b, err := Parse(mk(base()))
	if err != nil || b.Target != "replica-app" || b.Timeout != 30 || !b.HasTimeout {
		t.Fatalf("%v %+v", err, b)
	}
	b, err = Parse(without("target"))
	if err != nil || b.Target != "" {
		t.Fatalf("%v %+v", err, b)
	}
	b, err = Parse(without("timeout"))
	if err != nil || b.HasTimeout {
		t.Fatalf("%v %+v", err, b)
	}
	// Anything goes in the SQL itself.
	if _, err := Parse(with("sql", "DROP TABLE users; DELETE FROM x;\r\n\t-- ok")); err != nil {
		t.Fatal(err)
	}
}

func TestRejects(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"too big", []byte(`{"sql":"` + strings.Repeat("a", MaxBody) + `"}`), "limit"},
		{"not utf8", []byte("{\"why\":\"\xff\"}"), "UTF-8"},
		{"not json", []byte("{nope"), "not valid JSON"},
		{"array", []byte(`[]`), "JSON object"},
		{"trailing", append(mk(base()), " {}"...), "after the object"},
		{"duplicate", []byte(`{"why":"x","sql":"SELECT 1","sql":"SELECT 2"}`), "duplicate key"},
		{"unknown key", with("databse", "x"), `unknown key "databse"`},
		{"missing why", without("why"), `"why"`},
		{"missing sql", without("sql"), `"sql"`},
		{"timeout string", with("timeout", "30"), "whole number"},
		{"timeout float", with("timeout", 1.5), "whole number"},
		{"timeout zero", with("timeout", 0), "at least 1"},
		{"target number", with("target", 3), "must be a string"},
		{"target bad", with("target", "../x"), "not a target name"},
		{"why empty", with("why", ""), "why must be"},
		{"why long", with("why", strings.Repeat("x", 301)), "why must be"},
		{"why newline", with("why", "a\nb"), "one line"},
		{"why escape", with("why", "\x1b[31m"), "control character"},
		{"sql empty", with("sql", ""), "sql must be"},
		{"sql big", with("sql", strings.Repeat("x", MaxSQLBytes+1)), "sql must be"},
		{"sql NUL", with("sql", "SELECT '\x00'"), "control character"},
		{"half a surrogate pair", []byte(`{"why":"x","sql":"SELECT '` + `\` + `ud800'"}`), "surrogate"},
		{"sql ESC", with("sql", "SELECT '\x1b'"), "control character"},
	}
	for _, c := range cases {
		_, err := Parse(c.data)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}
