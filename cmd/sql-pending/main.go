// Command sql-pending holds agents' SQL requests until a human approves them.
//
//	sql-pending [--home DIR]               run the instance (TUI + HTTPS API)
//	sql-pending [--home DIR] fingerprint   print the server key, for agents to pin
//	sql-pending version                    print the version
//	sql-pending keygen|connect|whoami|targets|ask|result|withdraw …
//	                                       the agent's side (see internal/client)
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/api"
	"github.com/pjlsergeant/sql-pending/internal/client"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/tui"

	_ "github.com/pjlsergeant/sql-pending/internal/transport/execplugin"
)

func main() {
	if len(os.Args) > 1 && client.Commands[os.Args[1]] {
		os.Exit(client.Main(os.Args[1:], client.Env{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sql-pending:", err)
		os.Exit(1)
	}
}

func defaultHome() string {
	if h := os.Getenv("SQL_PENDING_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "sql-pending"
	}
	return filepath.Join(home, "sql-pending")
}

// version is what Go stamped into the binary: the tag for a release or
// "go install …@v1.2.3", a pseudo-version for a build from a checkout.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(unknown)"
}

func run() error {
	homeFlag := flag.String("home", defaultHome(), "instance directory (or set SQL_PENDING_HOME)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: sql-pending [--home DIR] [fingerprint]\n       sql-pending version\n\n")
		flag.PrintDefaults()
		fmt.Fprint(os.Stderr, "\n"+client.Usage)
	}
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	// Before the store: asking for the version must not create an instance.
	if *showVersion || flag.Arg(0) == "version" {
		fmt.Println("sql-pending", version())
		return nil
	}
	home, err := filepath.Abs(*homeFlag)
	if err != nil {
		return err
	}
	store, err := ops.OpenStore(home)
	if err != nil {
		return err
	}

	switch flag.Arg(0) {
	case "fingerprint":
		if !api.HaveCert(home) {
			// Creating it: not while another process may be doing the same.
			lock, err := store.Lock()
			if err != nil {
				return fmt.Errorf("%s: could not create the server certificate, try again: %w", home, err)
			}
			defer lock.Close()
		}
		_, fp, err := api.LoadOrCreateCert(home)
		if err != nil {
			return err
		}
		fmt.Println(fp)
		fmt.Fprintf(os.Stderr, "\nAgents set it as SQL_PENDING_SERVER_KEY='%s'\nor pin it with curl:\n  curl -k --pinnedpubkey '%s' --cert agent.crt --key agent.key https://HOST:PORT/targets\n", fp, fp)
		return nil
	case "":
	default:
		flag.Usage()
		return fmt.Errorf("unknown command %q", flag.Arg(0))
	}

	lock, err := store.Lock()
	if err != nil {
		if errors.Is(err, ops.ErrLocked) {
			return fmt.Errorf("%s: %w", home, err)
		}
		return err
	}
	defer lock.Close()

	cfg, err := config.Load(home)
	if err != nil {
		return err
	}
	reg, err := agents.Open(home)
	if err != nil {
		return err
	}
	core, loadErrs := ops.Open(store, cfg, reg)
	for _, e := range loadErrs {
		fmt.Fprintln(os.Stderr, "warning:", e)
	}
	cert, fp, err := api.LoadOrCreateCert(home)
	if err != nil {
		return err
	}
	errLog, err := api.OpenCappedLog(filepath.Join(home, "server.log"), 10<<20)
	if err != nil {
		return err
	}
	srv := api.New(core, reg, cert, fp, cfg.Pairing, errLog)
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		core.Close()
		return err
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(l) }()

	var notes []string
	for _, name := range cfg.TargetNames() {
		if t := cfg.Targets[name]; t.ReadOnly && !t.CredentialsReadOnly {
			notes = append(notes, fmt.Sprintf("%s is read-only as a session only: give it database credentials without write privileges, then set credentials_read_only = true.", name))
		}
	}
	if !cfg.Pairing {
		notes = append(notes, "Pairing is closed (pairing = false): unknown client keys are refused.")
	}

	model := tui.New(core, tui.Info{Home: home, Listen: l.Addr().String(), ServerFingerprint: fp, Notes: notes})
	_, tuiErr := tea.NewProgram(model, tea.WithAltScreen()).Run()

	core.Quiesce() // nothing new starts once the approver has quit
	srv.Shutdown()
	if n := core.RunningCount(); n > 0 {
		fmt.Fprintf(os.Stderr, "Stopping %d run(s); each is recorded as outcome unknown…\n", n)
	}
	core.Close()
	for _, m := range core.Unsaved() {
		fmt.Fprintln(os.Stderr, "WARNING:", m)
	}
	select {
	case err := <-serveErr:
		if err != nil && tuiErr == nil {
			return err
		}
	default:
	}
	return tuiErr
}
