package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"netload/internal/config"
)

// isolate points netload at an empty settings directory and clears every
// environment variable it reads.
func isolate(t *testing.T) (settingsPath string) {
	t.Helper()
	settingsPath = filepath.Join(t.TempDir(), "netload", "config.toml")
	t.Setenv(config.PathEnv, settingsPath)
	t.Setenv(tokenEnv, "")
	for _, s := range settings {
		t.Setenv(s.env, "")
	}
	return settingsPath
}

func TestSettingsPrecedence(t *testing.T) {
	path := isolate(t)

	r, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if r.duration("budget") != 15*time.Millisecond || r.port() != 7420 || r.get("crowded") != "hold" ||
		r.get("rate") != "" || r.get("progress") != "auto" || r.duration("retry-for") != 10*time.Minute {
		t.Fatalf("built-in values are %v", r.values)
	}
	if r.source["budget"] != "built in" {
		t.Fatalf("source %q", r.source["budget"])
	}

	var out bytes.Buffer
	if err := runConfig([]string{"set", "budget", "25ms"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := runConfig([]string{"set", "port", "7500"}, &out); err != nil {
		t.Fatal(err)
	}
	r, err = loadSettings()
	if err != nil || r.duration("budget") != 25*time.Millisecond || r.port() != 7500 || r.source["budget"] != path {
		t.Fatalf("after set: %v from %v, %v", r.values, r.source, err)
	}

	t.Setenv("NETLOAD_BUDGET", "5ms")
	r, err = loadSettings()
	if err != nil || r.duration("budget") != 5*time.Millisecond || r.source["budget"] != "$NETLOAD_BUDGET" || r.port() != 7500 {
		t.Fatalf("with the environment: %v from %v, %v", r.values, r.source, err)
	}

	out.Reset()
	if err := runConfig(nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"budget      5ms        from $NETLOAD_BUDGET", "port        7500       from " + path,
		"crowded     hold       from built in", "rate        (not set)", "token       (not set)",
		"remote-path netload    from built in", "settings file: " + path} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("netload config lacks %q:\n%s", want, out.String())
		}
	}

	t.Setenv("NETLOAD_BUDGET", "")
	if err := runConfig([]string{"unset", "budget"}, &out); err != nil {
		t.Fatal(err)
	}
	if r, _ = loadSettings(); r.duration("budget") != 15*time.Millisecond {
		t.Fatalf("after unset: %v", r.values)
	}
}

func TestBadSettingsAreRefusedWhereTheyAreFound(t *testing.T) {
	path := isolate(t)
	var out bytes.Buffer
	for _, bad := range [][]string{
		{"set", "budget", "soon"}, {"set", "budget", "0"}, {"set", "budget", "1h"},
		{"set", "crowded", "panic"}, {"set", "port", "70000"}, {"set", "rate", "fast"},
		{"set", "progress", "fancy"}, {"set", "retry-for", "-1s"}, {"set", "speed", "3"},
		{"set", "token", "secret"}, {"set", "budget"}, {"unset"}, {"token", "show"},
	} {
		if err := runConfig(bad, &out); err == nil {
			t.Errorf("netload config %v succeeded", bad)
		}
	}
	if exists, _ := os.Stat(path); exists != nil {
		t.Fatal("a refused setting still created the settings file")
	}

	// A bad value already in the file, or in the environment, stops the
	// command and says where it is.
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte("budget = \"never\"\n"), 0o644)
	if _, err := loadSettings(); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("a bad value in the file: %v", err)
	}
	os.WriteFile(path, nil, 0o644)
	t.Setenv("NETLOAD_PORT", "http")
	if _, err := loadSettings(); err == nil || !strings.Contains(err.Error(), "$NETLOAD_PORT") {
		t.Fatalf("a bad value in the environment: %v", err)
	}
}

func TestTokenIsFoundButNeverShown(t *testing.T) {
	path := isolate(t)
	if _, err := findToken("", path); err == nil {
		t.Fatal("a token was found where there is none")
	}
	if err := config.WriteToken(config.TokenPath(path), "from-the-file"); err != nil {
		t.Fatal(err)
	}
	if got, err := findToken("", path); got != "from-the-file" || err != nil {
		t.Fatalf("got %q, %v", got, err)
	}
	t.Setenv(tokenEnv, "from-the-environment")
	if got, _ := findToken("", path); got != "from-the-environment" {
		t.Fatalf("the environment did not win: %q", got)
	}
	if got, _ := findToken("from-the-flag", path); got != "from-the-flag" {
		t.Fatalf("the flag did not win: %q", got)
	}

	var out bytes.Buffer
	if err := runConfig(nil, &out); err != nil {
		t.Fatal(err)
	}
	if err := runConfig([]string{"token"}, &out); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); strings.Contains(text, "from-the-") || !strings.Contains(text, "token set, from $"+tokenEnv) {
		t.Fatalf("netload config printed:\n%s", text)
	}

	t.Setenv(tokenEnv, "")
	if runtime.GOOS != "windows" {
		os.Chmod(config.TokenPath(path), 0o644)
		if _, err := findToken("", path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("a token file others can read was used: %v", err)
		}
	}
}
