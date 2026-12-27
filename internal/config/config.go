// Package config loads an instance's config.toml (spec §7, §11).
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// DefaultText is written to a new instance.
const DefaultText = `# sql-pending instance configuration. See SPEC.md §7 and §11.

listen = "127.0.0.1:8443"     # widen on purpose, e.g. "0.0.0.0:8443"
pairing = true                # false: unknown client certificates are refused at the handshake
queue_expiry = "24h"          # undecided requests expire after this
refetch_window = "1h"         # results can be fetched again for this long after first delivery
# notify_command = ["curl", "-s", "-d", "@-", "https://ntfy.example/sql-pending"]

# No targets yet. An example:
#
# [targets.dev-app]
# description = "Dev app (orders, products)"  # shown to agents
# label = "DEV app"                           # its name in the TUI
# color = "green"                             # marker beside the name: a colour name, #rrggbb or ANSI number.
#                                             # Best not red: in the TUI red means something went wrong.
# confirm = "key"                             # "key" (press y) or "word:<word>" (type it)
# read_only = false                           # true: read-only session; also refuses write SQL on arrival
# max_timeout = 120
# transport = "exec"                          # the only transport: runs a plugin (docs/PLUGINS.md)
# concurrency_group = "dev-ssh"               # optional: targets in one group share run slots
#
# [targets.dev-app.expect]                    # where a run must actually connect, as the server reports it
# host = "dev-app"                            # the server's @@hostname
# port = 3306
# user = "app_ro"
# schema = "app"
#
# [targets.dev-app.exec]
# command = ["/path/to/sql-pending/examples/php-mysqli/pipe-php", "ssh", "dev-app", "php"]
# grace_seconds = 60                          # extra time for SSH prompts
# max_concurrent = 1
# not_sent_on_connect_failure = true          # ssh failing to connect proves the plugin never started
#
# [targets.dev-app.exec.params]               # handed to the plugin as given
# host = "127.0.0.1"
# user = "app_ro"
# database = "app"
`

// Target is one database destination.
type Target struct {
	Name        string
	Description string
	Label       string
	Color       string // as given
	ConfirmWord string // "" means confirm = "key"
	ReadOnly    bool
	// CredentialsReadOnly is the approver's statement that the target's credentials
	// have no write privileges. The app cannot check it.
	CredentialsReadOnly bool
	MaxTimeout          int // seconds
	Transport           string
	// ConcurrencyGroup is the run-slot group the target shares, "" for none:
	// targets in one group run at most the smallest of their max_concurrent
	// at once. Use SlotKey for scheduling.
	ConcurrencyGroup string
	Expect           transport.Destination
	Runner           transport.Runner
	// Digest is the SHA-256 of the target's canonical config: anything that
	// affects where and how it runs. Operations lock it in.
	Digest string
}

// SlotKey names the run slots the target uses: its group's, or its own.
// The prefixes keep a target's own slots apart from a group of the same name.
func (t *Target) SlotKey() string {
	if t.ConcurrencyGroup != "" {
		return "group:" + t.ConcurrencyGroup
	}
	return "target:" + t.Name
}

// Config is an instance's configuration.
type Config struct {
	Home          string
	Listen        string
	Pairing       bool
	QueueExpiry   time.Duration
	RefetchWindow time.Duration
	NotifyCommand []string
	Targets       map[string]*Target
}

// TargetNames returns the target names, sorted.
func (c *Config) TargetNames() []string {
	var names []string
	for n := range c.Targets {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Path is config.toml in home.
func Path(home string) string { return filepath.Join(home, "config.toml") }

// Load reads home/config.toml, writing the default first if it is missing.
func Load(home string) (*Config, error) {
	p := Path(home)
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(p, []byte(DefaultText), 0o600); err != nil {
			return nil, err
		}
		data = []byte(DefaultText)
	} else if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s:\n%w", p, err)
	}
	cfg.Home = home
	return cfg, nil
}

var (
	targetName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	colorPattern = regexp.MustCompile(`^(#[0-9a-fA-F]{6}|[0-9]{1,3})$`)
	confirmWord  = regexp.MustCompile(`^word:([A-Za-z0-9_-]{1,40})$`)
)

// NamedColors maps the colour names config accepts to hex.
var NamedColors = map[string]string{
	"red": "#d70000", "green": "#00875f", "yellow": "#d7af00", "blue": "#005fd7",
	"magenta": "#af00af", "cyan": "#00afaf", "orange": "#d75f00", "white": "#ffffff", "black": "#000000",
	"grey": "#808080", "gray": "#808080",
}

// ColorHex returns a colour lipgloss accepts.
func (t *Target) ColorHex() string {
	if hex, ok := NamedColors[strings.ToLower(t.Color)]; ok {
		return hex
	}
	return t.Color
}

type errorList []string

func (e *errorList) add(format string, a ...any) { *e = append(*e, fmt.Sprintf(format, a...)) }

// Parse decodes and checks config text, reporting every problem at once.
func Parse(data []byte) (*Config, error) {
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, err
	}
	var errs errorList
	cfg := &Config{
		Listen: "127.0.0.1:8443", Pairing: true, QueueExpiry: 24 * time.Hour, RefetchWindow: time.Hour,
		Targets: map[string]*Target{},
	}
	for k, v := range raw {
		switch k {
		case "listen":
			s, ok := v.(string)
			if _, _, err := net.SplitHostPort(s); !ok || err != nil {
				errs.add("listen must be host:port, got %v", v)
			}
			cfg.Listen = s
		case "pairing":
			b, ok := v.(bool)
			if !ok {
				errs.add("pairing must be true or false")
			}
			cfg.Pairing = b
		case "queue_expiry", "refetch_window":
			s, _ := v.(string)
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				errs.add("%s must be a duration like \"24h\", got %v", k, v)
			}
			if k == "queue_expiry" {
				cfg.QueueExpiry = d
			} else {
				cfg.RefetchWindow = d
			}
		case "notify_command":
			cfg.NotifyCommand = stringList(v)
			if len(cfg.NotifyCommand) == 0 {
				errs.add("notify_command must be a non-empty list of strings")
			}
		case "targets":
			tables, ok := v.(map[string]any)
			if !ok {
				errs.add("targets must be tables: [targets.<name>]")
				continue
			}
			for name, tv := range tables {
				table, ok := tv.(map[string]any)
				if !ok {
					errs.add("targets.%s must be a table", name)
					continue
				}
				if t := parseTarget(name, table, &errs); t != nil {
					cfg.Targets[name] = t
				}
			}
		default:
			errs.add("unknown key %q", k)
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, errors.New("  " + strings.Join(errs, "\n  "))
	}
	return cfg, nil
}

func stringList(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, a := range list {
		s, ok := a.(string)
		if !ok || s == "" {
			return nil
		}
		out = append(out, s)
	}
	return out
}

func parseTarget(name string, table map[string]any, errs *errorList) *Target {
	before := len(*errs)
	at := func(format string, a ...any) { errs.add("targets."+name+": "+format, a...) }
	if !targetName.MatchString(name) {
		at("names are lowercase letters, digits and -")
	}
	t := &Target{Name: name, Label: name, MaxTimeout: 120}
	have := map[string]bool{}
	str := func(k string) string {
		s, ok := table[k].(string)
		if !ok {
			at("%s must be a string", k)
		}
		return s
	}
	for k, v := range table {
		have[k] = true
		switch k {
		case "description":
			t.Description = str(k)
			if t.Description == "" || len(t.Description) > 300 || strings.ContainsAny(t.Description, "\n\r") {
				at("description must be one line, 1–300 characters")
			}
		case "label":
			t.Label = str(k)
		case "color":
			t.Color = str(k)
			c := strings.ToLower(t.Color)
			if _, ok := NamedColors[c]; !ok && !colorPattern.MatchString(c) {
				at("color %q is not a colour name, #rrggbb or ANSI number", t.Color)
			}
		case "confirm":
			s := str(k)
			if m := confirmWord.FindStringSubmatch(s); m != nil {
				t.ConfirmWord = m[1]
			} else if s != "key" {
				at(`confirm must be "key" or "word:<word>"`)
			}
		case "read_only", "credentials_read_only":
			b, ok := v.(bool)
			if !ok {
				at("%s must be true or false", k)
			}
			if k == "read_only" {
				t.ReadOnly = b
			} else {
				t.CredentialsReadOnly = b
			}
		case "max_timeout":
			n, ok := v.(int64)
			if !ok || n < 1 || n > 3600 {
				at("max_timeout must be 1–3600 seconds")
			}
			t.MaxTimeout = int(n)
		case "transport":
			t.Transport = str(k)
		case "concurrency_group":
			t.ConcurrencyGroup = str(k)
			if !targetName.MatchString(t.ConcurrencyGroup) {
				at("concurrency_group: names are lowercase letters, digits and -")
			}
		case "expect":
			e, ok := v.(map[string]any)
			if !ok {
				at("expect must be a table")
				continue
			}
			parseExpect(e, &t.Expect, at)
		default:
			if _, isTransport := transport.Lookup(k); !isTransport {
				at("unknown key %q", k)
			}
		}
	}
	for _, k := range []string{"description", "color", "confirm", "read_only", "transport", "expect"} {
		if !have[k] {
			at("%s is required", k)
		}
	}
	if _, isString := table["transport"].(string); isString { // else already reported
		factory, ok := transport.Lookup(t.Transport)
		if !ok {
			at("unknown transport %q (known: %s)", t.Transport, strings.Join(transport.Names(), ", "))
		} else {
			sub, _ := table[t.Transport].(map[string]any)
			if sub == nil {
				at("needs a [targets.%s.%s] table", name, t.Transport)
			} else if r, err := factory(name, sub); err != nil {
				at("%s: %v", t.Transport, err)
			} else {
				t.Runner = r
			}
		}
		for k := range table {
			if _, isTransport := transport.Lookup(k); isTransport && k != t.Transport {
				at("has a [%s] table but transport is %q", k, t.Transport)
			}
		}
	}
	canon, _ := json.Marshal(table) // map keys are sorted: canonical
	sum := sha256.Sum256(canon)
	t.Digest = hex.EncodeToString(sum[:])
	if len(*errs) > before {
		return nil
	}
	return t
}

func parseExpect(e map[string]any, d *transport.Destination, at func(string, ...any)) {
	for _, k := range []string{"host", "port", "user", "schema"} {
		if _, ok := e[k]; !ok {
			at("expect.%s is required", k)
		}
	}
	for k, v := range e {
		switch k {
		case "host", "user", "schema":
			s, ok := v.(string)
			if !ok || s == "" {
				at("expect.%s must be a non-empty string", k)
			}
			switch k {
			case "host":
				d.Host = s
			case "user":
				d.User = s
			default:
				d.Schema = s
			}
		case "port":
			n, ok := v.(int64)
			if !ok || n < 1 || n > 65535 {
				at("expect.port must be 1–65535")
			}
			d.Port = int(n)
		default:
			at("unknown key expect.%s", k)
		}
	}
}
