package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func known(key string) bool { return key == "budget" || key == "port" || key == "crowded" }

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "netload", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadAcceptsQuotedAndBareValues(t *testing.T) {
	path := write(t, "# my settings\r\nbudget = \"20ms\"   # generous\n\nport=7500\ncrowded = yield # bare text\n")
	f, err := Read(path, known)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"budget": "20ms", "port": "7500", "crowded": "yield"}
	for key, value := range want {
		if f.Values[key] != value {
			t.Errorf("%s = %q, want %q", key, f.Values[key], value)
		}
	}
	if len(f.Values) != len(want) {
		t.Errorf("read %v", f.Values)
	}
}

func TestMissingFileIsEmpty(t *testing.T) {
	f, err := Read(filepath.Join(t.TempDir(), "nothing", "config.toml"), known)
	if err != nil || len(f.Values) != 0 {
		t.Fatalf("got %v, %v", f, err)
	}
}

func TestReadRejectsWhatItDoesNotUnderstand(t *testing.T) {
	for text, want := range map[string]string{
		"speed = 3\n":                "no setting called",
		"[send]\nbudget = \"1ms\"\n": "sections are not supported",
		"budget\n":                   "expected key = value",
		"budget = \"20ms\n":          "closing quote",
		"budget = \"20ms\" extra\n":  "unexpected text",
		"budget =\n":                 "value is missing",
		"budget = 1ms\nbudget=2ms\n": "set twice",
		"bud get = 1ms\n":            "not a setting's name",
	} {
		_, err := Read(write(t, text), known)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error containing %q", text, err, want)
		}
		if err != nil && !strings.Contains(err.Error(), "line ") {
			t.Errorf("%q: error %q does not say which line", text, err)
		}
	}
}

func TestSetAndUnsetKeepEverythingElse(t *testing.T) {
	path := write(t, "# keep me\nbudget = \"20ms\"\n# and me\nport = 7500\n")
	f, err := Read(path, known)
	if err != nil {
		t.Fatal(err)
	}
	f.Set("budget", "5ms")
	f.Set("crowded", "yield")
	if !f.Unset("port") || f.Unset("port") {
		t.Fatal("Unset should report whether the key was set")
	}
	f.Set("port", "7420")
	if err := f.Write(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	want := "# keep me\nbudget = \"5ms\"\n# and me\ncrowded = \"yield\"\nport = 7420\n"
	if string(got) != want {
		t.Fatalf("file is\n%s\nwant\n%s", got, want)
	}
	again, err := Read(path, known)
	if err != nil || again.Values["budget"] != "5ms" || again.Values["port"] != "7420" || again.Values["crowded"] != "yield" {
		t.Fatalf("reading it back: %v, %v", again, err)
	}
}

func TestWriteCreatesTheDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "config.toml")
	f, _ := Read(path, known)
	f.Set("budget", "9ms")
	if err := f.Write(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "budget = \"9ms\"\n" {
		t.Fatalf("file is %q", got)
	}
}

func TestTokenFile(t *testing.T) {
	path := TokenPath(filepath.Join(t.TempDir(), "netload", "config.toml"))
	if token, err := ReadToken(path); token != "" || err != nil {
		t.Fatalf("no file: got %q, %v", token, err)
	}
	if err := WriteToken(path, "  s3cret \n"); err != nil {
		t.Fatal(err)
	}
	if token, err := ReadToken(path); token != "s3cret" || err != nil {
		t.Fatalf("got %q, %v", token, err)
	}
	if err := WriteToken(path, " "); err == nil {
		t.Error("an empty token was accepted")
	}
	if err := WriteToken(path, "two\nlines"); err == nil {
		t.Error("a two-line token was accepted")
	}
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode is %v, %v; want 0600", info.Mode().Perm(), err)
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if token, err := ReadToken(path); err == nil || token != "" || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %04o: got %q, %v; want a refusal", mode, token, err)
		}
	}
}
