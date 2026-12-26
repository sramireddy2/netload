package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"netload/internal/config"
	"netload/internal/console"
	"netload/internal/transfer"
	"netload/internal/tui"
)

// setting is one thing a user can fix once instead of typing it as a flag
// every time. Each is looked for in three places, first found wins: the
// flag of the same name, the environment variable, the settings file. If
// none of them has it, the built-in value applies.
type setting struct {
	key   string
	env   string
	built string // the built-in value; "" means not set
	help  string
	check func(value string) error
}

func checkDuration(low, high time.Duration) func(string) error {
	return func(value string) error {
		d, err := time.ParseDuration(value)
		if err != nil {
			return errors.New("expected a duration such as 15ms, 30s or 10m")
		}
		if d < low || d > high {
			return fmt.Errorf("must be between %v and %v", low, high)
		}
		return nil
	}
}

var settings = []setting{
	{"budget", "NETLOAD_BUDGET", transfer.DefaultBudget.String(),
		"latency netload may add for other traffic", checkDuration(time.Millisecond, 10*time.Second)},
	{"crowded", "NETLOAD_CROWDED", "hold",
		"when other traffic keeps the link's queue full: hold or yield", func(v string) error {
			if v != "hold" && v != "yield" {
				return errors.New("must be hold or yield")
			}
			return nil
		}},
	{"rate", "NETLOAD_RATE", "",
		"never send faster than this, such as 16mbit", func(v string) error {
			_, err := transfer.ParseRate(v)
			return err
		}},
	{"port", "NETLOAD_PORT", "7420",
		"the receiver's port", func(v string) error {
			if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
				return errors.New("must be a port number, 1 to 65535")
			}
			return nil
		}},
	{"progress", "NETLOAD_PROGRESS", string(tui.ModeAuto),
		"what to show while sending: auto, dash, plain or none", func(v string) error {
			_, err := tui.ParseMode(v)
			return err
		}},
	{"retry-for", "NETLOAD_RETRY_FOR", "10m0s",
		"how long to keep reconnecting without progress; 0 never retries", checkDuration(0, 24*time.Hour)},
	{"cc", "NETLOAD_CC", "",
		"congestion control algorithm to ask the kernel for, such as bbr", checkCongestionName},
	{"ssh", "NETLOAD_SSH", "ssh",
		"the ssh command that starts the receiver, such as ssh -p 2222", notEmpty},
	{"remote-path", "NETLOAD_REMOTE_PATH", "netload",
		"where netload is on the hosts you send to", notEmpty},
}

func notEmpty(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("must not be empty")
	}
	return nil
}

func findSetting(key string) *setting {
	for i := range settings {
		if settings[i].key == key {
			return &settings[i]
		}
	}
	return nil
}

// resolved is every setting's value and where it came from.
type resolved struct {
	path   string // the settings file
	values map[string]string
	source map[string]string
}

// loadSettings works out every setting from the environment and the
// settings file. A value that makes no sense is an error naming where it
// was found, not something to fall back from silently.
func loadSettings() (*resolved, error) {
	path, err := config.Path()
	if err != nil {
		return nil, err
	}
	file, err := config.Read(path, func(key string) bool { return findSetting(key) != nil })
	if err != nil {
		return nil, err
	}
	r := &resolved{path: path, values: map[string]string{}, source: map[string]string{}}
	for _, s := range settings {
		value, source := s.built, "built in"
		if v, ok := file.Values[s.key]; ok {
			if err := s.check(v); err != nil {
				return nil, fmt.Errorf("%s: %s = %q: %w", path, s.key, v, err)
			}
			value, source = v, path
		}
		if v := os.Getenv(s.env); v != "" {
			if err := s.check(v); err != nil {
				return nil, fmt.Errorf("$%s = %q: %w", s.env, v, err)
			}
			value, source = v, "$"+s.env
		}
		r.values[s.key], r.source[s.key] = value, source
	}
	return r, nil
}

func (r *resolved) get(key string) string { return r.values[key] }

func (r *resolved) duration(key string) time.Duration {
	d, _ := time.ParseDuration(r.values[key]) // checked when loaded
	return d
}

func (r *resolved) port() int {
	n, _ := strconv.Atoi(r.values["port"]) // checked when loaded
	return n
}

// findToken returns the shared secret: the flag if given, else the
// environment variable, else the token file.
func findToken(flagValue, settingsPath string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv(tokenEnv); v != "" {
		return v, nil
	}
	token, err := config.ReadToken(config.TokenPath(settingsPath))
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", errors.New("a token is required: use --token, set " + tokenEnv + `, or store one with "netload config token set"`)
	}
	return token, nil
}

func configUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  netload config                        show every setting and where it comes from
  netload config set <setting> <value>  keep a setting in your settings file
  netload config unset <setting>        take it out again
  netload config path                   print where the settings file is
  netload config token                  say whether a token is stored (never shows it)
  netload config token new              make a long random token and store it
  netload config token set              store the token, read from the terminal or standard input

A setting is looked for in three places, and the first that has it wins: the
flag of the same name on the command line, the environment variable, your
settings file.

Settings:
`)
	for _, s := range settings {
		fmt.Fprintf(w, "  %-11s %s ($%s)\n", s.key, s.help, s.env)
	}
}

func runConfig(args []string, out io.Writer) error {
	if len(args) == 0 {
		return showConfig(out)
	}
	switch args[0] {
	case "-h", "--help", "help":
		configUsage(out)
		return nil
	case "path":
		path, err := config.Path()
		if err != nil {
			return err
		}
		fmt.Fprintln(out, path)
		return nil
	case "set":
		if len(args) != 3 {
			return errors.New("usage: netload config set <setting> <value>")
		}
		return setConfig(args[1], args[2], out)
	case "unset":
		if len(args) != 2 {
			return errors.New("usage: netload config unset <setting>")
		}
		return setConfig(args[1], "", out)
	case "token":
		return runConfigToken(args[1:], out)
	}
	configUsage(os.Stderr)
	return flag.ErrHelp
}

func showConfig(out io.Writer) error {
	r, err := loadSettings()
	if err != nil {
		return err
	}
	for _, s := range settings {
		value := r.values[s.key]
		if value == "" {
			value = "(not set)"
		}
		fmt.Fprintf(out, "%-11s %-10s from %s\n", s.key, value, r.source[s.key])
	}
	_, where, err := tokenStatus(r.path)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%-11s %s\n", "token", where)
	fmt.Fprintf(out, "\nsettings file: %s\n", r.path)
	return nil
}

// setConfig writes one setting to the file, or removes it if value is "".
func setConfig(key, value string, out io.Writer) error {
	s := findSetting(key)
	if s == nil {
		if key == "token" {
			return errors.New(`the token is not kept in the settings file: use "netload config token set"`)
		}
		names := make([]string, len(settings))
		for i := range settings {
			names[i] = settings[i].key
		}
		return fmt.Errorf("there is no setting called %q (there are: %s)", key, strings.Join(names, ", "))
	}
	path, err := config.Path()
	if err != nil {
		return err
	}
	file, err := config.Read(path, func(key string) bool { return findSetting(key) != nil })
	if err != nil {
		return err
	}
	if value == "" {
		if !file.Unset(key) {
			fmt.Fprintf(out, "%s was not set in %s\n", key, path)
			return nil
		}
	} else {
		if err := s.check(value); err != nil {
			return fmt.Errorf("%s = %q: %w", key, value, err)
		}
		file.Set(key, value)
	}
	if err := file.Write(); err != nil {
		return err
	}
	if value == "" {
		fmt.Fprintf(out, "%s removed from %s\n", key, path)
	} else {
		fmt.Fprintf(out, "%s = %s saved in %s\n", key, value, path)
	}
	if os.Getenv(s.env) != "" {
		fmt.Fprintf(out, "note: $%s is set and takes precedence over the file\n", s.env)
	}
	return nil
}

// tokenStatus says whether a token will be found and where, never what it
// is.
func tokenStatus(settingsPath string) (found bool, where string, err error) {
	if os.Getenv(tokenEnv) != "" {
		return true, "set, from $" + tokenEnv, nil
	}
	path := config.TokenPath(settingsPath)
	token, err := config.ReadToken(path)
	if err != nil {
		return false, "", err
	}
	if token != "" {
		return true, "set, from " + path, nil
	}
	return false, "(not set)", nil
}

func runConfigToken(args []string, out io.Writer) error {
	settingsPath, err := config.Path()
	if err != nil {
		return err
	}
	path := config.TokenPath(settingsPath)
	switch {
	case len(args) == 0:
		_, where, err := tokenStatus(settingsPath)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "token %s\n", where)
		return nil
	case len(args) == 1 && args[0] == "set":
		var token string
		if console.IsTerminal(os.Stdin) {
			fmt.Fprint(os.Stderr, "token (not shown): ")
			token, err = console.ReadSecret(os.Stdin)
			fmt.Fprintln(os.Stderr)
		} else {
			token, err = bufio.NewReader(os.Stdin).ReadString('\n')
			if err == io.EOF && token != "" {
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("reading the token: %w", err)
		}
		if err := config.WriteToken(path, token); err != nil {
			return err
		}
		fmt.Fprintf(out, "token saved in %s, readable only by you\n", path)
		return nil
	case len(args) == 1 && args[0] == "new":
		// Never replace a token silently: the other machine holds the old
		// one, and would be locked out.
		if existing, err := config.ReadToken(path); err != nil {
			return err
		} else if existing != "" {
			return fmt.Errorf("%s already holds a token; \"netload config token unset\" removes it first", path)
		}
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return err
		}
		if err := config.WriteToken(path, base64.RawURLEncoding.EncodeToString(raw[:])); err != nil {
			return err
		}
		fmt.Fprintf(out, "a new random token is saved in %s, readable only by you\n", path)
		fmt.Fprintln(out, "The other machine needs the same file in the same place. Copy it over a")
		fmt.Fprintln(out, "channel you trust, for example:")
		fmt.Fprintf(out, "  scp -p %s <host>:%s\n", path, tildePath(path))
		return nil
	case len(args) == 1 && args[0] == "unset":
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Fprintf(out, "token removed from %s\n", path)
		return nil
	}
	return errors.New("usage: netload config token [new|set|unset]")
}

// tildePath writes a path under the home directory as "~/...", the way it
// would be spelled on another machine.
func tildePath(path string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(rel, "..") {
			return "'~/" + filepath.ToSlash(rel) + "'"
		}
	}
	return path
}
