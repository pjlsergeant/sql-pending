package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/pjlsergeant/sql-pending/internal/transport/execplugin"
)

const target = `
[targets.replica-app]
description = "Production replica of app"
label = "PROD REPLICA app"
color = "red"
confirm = "word:replica"
read_only = true
transport = "exec"
[targets.replica-app.expect]
host = "app-replica"
port = 3306
user = "app_ro"
schema = "app"
[targets.replica-app.exec]
command = ["ssh", "db-host", "php"]
[targets.replica-app.exec.params]
db = 3
`

func TestDefaultsAndTarget(t *testing.T) {
	cfg, err := Parse([]byte(DefaultText))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8443" || !cfg.Pairing || cfg.QueueExpiry != 24*time.Hour || len(cfg.Targets) != 0 {
		t.Fatalf("defaults: %+v", cfg)
	}
	cfg, err = Parse([]byte(DefaultText + target))
	if err != nil {
		t.Fatal(err)
	}
	tg := cfg.Targets["replica-app"]
	if tg == nil || tg.ConfirmWord != "replica" || !tg.ReadOnly || tg.Expect.Port != 3306 || tg.Runner == nil || tg.MaxTimeout != 120 || len(tg.Digest) != 64 {
		t.Fatalf("target: %+v", tg)
	}
}

func TestDigestTracksEverythingThatMatters(t *testing.T) {
	a, _ := Parse([]byte(target))
	b, _ := Parse([]byte(strings.Replace(target, "db = 3", "db = 4", 1)))
	c, _ := Parse([]byte(strings.Replace(target, `host = "app-replica"`, `host = "app-primary"`, 1)))
	d, _ := Parse([]byte("# a comment\n" + target))
	da, db, dc, dd := a.Targets["replica-app"].Digest, b.Targets["replica-app"].Digest, c.Targets["replica-app"].Digest, d.Targets["replica-app"].Digest
	if da == db || da == dc || da != dd {
		t.Fatalf("digests: %s %s %s %s", da, db, dc, dd)
	}
}

func TestRejectsAndReportsAllErrors(t *testing.T) {
	bad := `
hostname = "x"
listen = "nope"
[targets.Bad_Name]
description = "x"
[targets.t2]
description = "x"
color = "chartreuse-ish"
confirm = "maybe"
read_only = "yes"
transport = "carrier-pigeon"
[targets.t2.expect]
host = "h"
`
	_, err := Parse([]byte(bad))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{
		`unknown key "hostname"`, "listen must be", "Bad_Name: names are lowercase", "Bad_Name: confirm is required",
		"t2: color", "t2: confirm must be", "t2: read_only must be", `unknown transport "carrier-pigeon"`, "expect.port is required",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%s", want, err)
		}
	}
}

func TestTransportTableValidated(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(target, `command = ["ssh", "db-host", "php"]`, "command = []", 1)))
	if err == nil || !strings.Contains(err.Error(), "command must be a non-empty list") {
		t.Fatalf("got %v", err)
	}
	_, err = Parse([]byte(strings.Replace(target, "transport = \"exec\"", "transport = \"exec\"\nconcurrency_group = \"Bad Group\"", 1)))
	if err == nil || !strings.Contains(err.Error(), "concurrency_group") {
		t.Fatalf("got %v", err)
	}
	cfg, err := Parse([]byte(target))
	if err != nil || cfg.Targets["replica-app"].SlotKey() != "target:replica-app" {
		t.Fatalf("default group: %v", err)
	}
	_, err = Parse([]byte(strings.Replace(target, `command = ["ssh", "db-host", "php"]`, "command = [\"p\"]\npassword = \"x\"", 1)))
	if err == nil || !strings.Contains(err.Error(), `unknown key "password"`) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadCreatesDefault(t *testing.T) {
	home := t.TempDir()
	if _, err := Load(home); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(home, "config.toml"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config not created 600: %v %v", st, err)
	}
}

func TestEmptyTransportIsAnError(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(target, `transport = "exec"`, `transport = ""`, 1)))
	if err == nil || !strings.Contains(err.Error(), "unknown transport") {
		t.Fatalf("got %v", err)
	}
}
