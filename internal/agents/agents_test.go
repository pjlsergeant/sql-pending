package agents

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPairingLifecycle(t *testing.T) {
	home := t.TempDir()
	r, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if isNew, _ := r.RequestPairing("fp1", "reports", "1.2.3.4:5"); !isNew {
		t.Fatal("first request should be new")
	}
	if isNew, _ := r.RequestPairing("fp1", "reports again", "1.2.3.4:6"); isNew {
		t.Fatal("repeat request should not be new")
	}
	if p := r.Pending(); len(p) != 1 || p[0].NameHint != "reports again" {
		t.Fatalf("pending %+v", p)
	}
	if _, err := r.Pair("fp1", "reports", []string{"dev-app"}, "replica-app", nil); err == nil {
		t.Fatal("default outside targets accepted")
	}
	a, err := r.Pair("fp1", "reports", []string{"dev-app"}, "dev-app", nil)
	if err != nil || a.PairingID == "" {
		t.Fatal(err)
	}
	if _, err := r.Pair("fp2", "reports", nil, "", nil); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if len(r.Pending()) != 0 {
		t.Fatal("pairing did not clear the request")
	}
	st, _ := os.Stat(filepath.Join(home, "agents.toml"))
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}

	// Survives a reload.
	r2, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	got := r2.Lookup("fp1")
	if got == nil || got.Name != "reports" || !got.Allowed("dev-app") || got.Allowed("replica-app") || got.PairingID != a.PairingID {
		t.Fatalf("reloaded %+v", got)
	}

	// Re-pairing gives a new pairing id.
	r2.Unpair("fp1", false)
	b, _ := r2.Pair("fp1", "reports", []string{"dev-app"}, "", nil)
	if b.PairingID == a.PairingID {
		t.Fatal("re-pair kept the pairing id")
	}

	// Dismiss blocks.
	r2.RequestPairing("fp3", "evil", "")
	r2.Dismiss("fp3")
	if _, err := r2.RequestPairing("fp3", "evil", ""); err == nil || !r2.Blocked("fp3") {
		t.Fatal("dismissed key can ask again")
	}
}

func TestPairedAndBlockedIsAnError(t *testing.T) {
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "agents.toml"), []byte(`
[agents."fp1"]
name = "x"
pairing_id = "p"
[blocked]
fingerprints = ["fp1"]
`), 0o600)
	if _, err := Open(home); err == nil {
		t.Fatal("contradictory agents.toml accepted")
	}
}

func TestRename(t *testing.T) {
	r, _ := Open(t.TempDir())
	r.Pair("fp1", "one", nil, "", nil)
	r.Pair("fp2", "two", nil, "", nil)
	if err := r.Rename("fp1", "two", nil); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if err := r.Rename("fp1", "uno", nil); err != nil || r.Lookup("fp1").Name != "uno" {
		t.Fatal(err)
	}
}

// breakSaves makes agents.toml unwritable until the returned func runs.
func breakSaves(t *testing.T, home string) func() {
	t.Helper()
	tmp := filepath.Join(home, "agents.toml.tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	return func() { os.Remove(tmp) }
}

func TestFailedSaves(t *testing.T) {
	home := t.TempDir()
	r, _ := Open(home)
	r.Pair("fp1", "one", nil, "", nil)
	r.RequestPairing("fp2", "two", "")
	r.Dismiss("fp3")
	fix := breakSaves(t, home)

	// Giving access: undone completely.
	if _, err := r.Pair("fp2", "two", nil, "", nil); err == nil || r.Lookup("fp2") != nil || len(r.Pending()) != 1 {
		t.Fatalf("failed pairing: %v", err)
	}
	if _, err := r.Pair("fp3", "three", nil, "", nil); err == nil || !r.Blocked("fp3") {
		t.Fatalf("a failed pairing unblocked the key: %v", err)
	}
	if err := r.Unblock("fp3", nil); err == nil || !r.Blocked("fp3") {
		t.Fatalf("failed unblock took effect: %v", err)
	}

	// Taking it away: stands, and is retried until the file agrees.
	if err := r.Unpair("fp1", true); err == nil || r.Lookup("fp1") != nil {
		t.Fatalf("failed block: %v", err)
	}
	if saved, err := r.Retry(); saved || err == nil {
		t.Fatal("retry claimed to save")
	}
	fix()
	if saved, err := r.Retry(); !saved || err != nil {
		t.Fatalf("retry: %v %v", saved, err)
	}
	r2, err := Open(home)
	if err != nil || r2.Lookup("fp1") != nil || !r2.Blocked("fp1") {
		t.Fatalf("the block did not survive a restart: %v", err)
	}
}
