// Package config reads and edits netload's settings file and its token
// file.
//
// The settings file is a list of "key = value" lines, a small subset of
// TOML: no sections, no arrays. Text values are quoted, numbers are not;
// when reading, a value that should have been quoted is accepted bare. A #
// starts a comment. Which keys exist, and what values they may take, is the
// caller's business: this package only knows the file.
//
// The token is kept in a file of its own, next to the settings, because a
// settings file gets copied, pasted and shown to people, and a secret must
// not travel with it. The token file is only read if nobody else can.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// PathEnv names the environment variable that moves the settings file.
const PathEnv = "NETLOAD_CONFIG"

// Path is where the settings file lives: $NETLOAD_CONFIG if set, otherwise
// netload/config.toml in the user's configuration directory.
func Path() (string, error) {
	if path := os.Getenv(PathEnv); path != "" {
		return path, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot find your configuration directory: %w", err)
	}
	return filepath.Join(dir, "netload", "config.toml"), nil
}

// TokenPath is the token file that goes with the settings file at path.
func TokenPath(path string) string {
	return filepath.Join(filepath.Dir(path), "token")
}

// File is a settings file: its values, and its lines as they were written,
// so that editing one setting leaves comments and everything else alone.
type File struct {
	Path   string
	Values map[string]string
	lines  []string
	at     map[string]int // key -> index into lines
}

// Read loads the settings file at path. A file that does not exist is an
// empty one. known says which keys exist; any other is an error, as is a
// line that is not "key = value".
func Read(path string, known func(key string) bool) (*File, error) {
	f := &File{Path: path, Values: map[string]string{}, at: map[string]int{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if text == "" {
		return f, nil
	}
	f.lines = strings.Split(text, "\n")
	for i, line := range f.lines {
		key, value, ok, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, i+1, err)
		}
		if !ok {
			continue
		}
		if !known(key) {
			return nil, fmt.Errorf("%s line %d: there is no setting called %q", path, i+1, key)
		}
		if _, twice := f.at[key]; twice {
			return nil, fmt.Errorf("%s line %d: %q is set twice", path, i+1, key)
		}
		f.Values[key], f.at[key] = value, i
	}
	return f, nil
}

// parseLine reads one line. ok is false for a blank line or a comment.
func parseLine(line string) (key, value string, ok bool, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false, nil
	}
	if strings.HasPrefix(line, "[") {
		return "", "", false, errors.New("sections are not supported: write plain key = value lines")
	}
	key, rest, found := strings.Cut(line, "=")
	key, rest = strings.TrimSpace(key), strings.TrimSpace(rest)
	if !found || key == "" {
		return "", "", false, errors.New("expected key = value")
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "", "", false, fmt.Errorf("%q is not a setting's name", key)
		}
	}
	if strings.HasPrefix(rest, `"`) {
		end := 1
		for end < len(rest) && rest[end] != '"' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(rest) {
			return "", "", false, errors.New("a quoted value is missing its closing quote")
		}
		value, err = strconv.Unquote(rest[:end+1])
		if err != nil {
			return "", "", false, errors.New("a quoted value is malformed")
		}
		if tail := strings.TrimSpace(rest[end+1:]); tail != "" && !strings.HasPrefix(tail, "#") {
			return "", "", false, errors.New("unexpected text after the value")
		}
		return key, value, true, nil
	}
	if cut := strings.Index(rest, "#"); cut >= 0 {
		rest = strings.TrimSpace(rest[:cut])
	}
	if rest == "" {
		return "", "", false, errors.New("the value is missing")
	}
	return key, rest, true, nil
}

// formatLine writes a setting the way TOML wants it: whole numbers bare,
// everything else quoted.
func formatLine(key, value string) string {
	if _, err := strconv.ParseInt(value, 10, 64); err == nil {
		return key + " = " + value
	}
	return key + " = " + strconv.Quote(value)
}

// Set gives key a value, in place if the file already sets it.
func (f *File) Set(key, value string) {
	line := formatLine(key, value)
	if i, ok := f.at[key]; ok {
		f.lines[i] = line
	} else {
		f.at[key] = len(f.lines)
		f.lines = append(f.lines, line)
	}
	f.Values[key] = value
}

// Unset removes key and reports whether the file had set it.
func (f *File) Unset(key string) bool {
	i, ok := f.at[key]
	if !ok {
		return false
	}
	f.lines = append(f.lines[:i], f.lines[i+1:]...)
	delete(f.at, key)
	delete(f.Values, key)
	for k, at := range f.at {
		if at > i {
			f.at[k] = at - 1
		}
	}
	return true
}

// Write saves the file, creating its directory if need be.
func (f *File) Write() error {
	text := ""
	if len(f.lines) > 0 {
		text = strings.Join(f.lines, "\n") + "\n"
	}
	return writeFile(f.Path, []byte(text), 0o644)
}

// writeFile replaces path in one step, so that a crash leaves either the
// old contents or the new, and never gives the file looser permissions on
// the way.
func writeFile(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	// The directory may come to hold the token: keep it to its owner.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".netload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadToken returns the token in the file at path, or "" if there is no
// such file. It refuses a file that anyone but its owner can read: a shared
// secret that others on the machine can read is not one.
func ReadToken(path string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file", path)
	}
	// Windows has no such permission bits; there the file is protected by
	// the profile directory it lives in.
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return "", fmt.Errorf("%s can be read by other users (mode %04o): run chmod 600 on it, or netload will not use it", path, perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("%s holds more than one line", path)
	}
	return token, nil
}

// WriteToken saves the token at path, readable by its owner only.
func WriteToken(path, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("the token is empty")
	}
	if strings.ContainsAny(token, "\r\n") {
		return errors.New("the token must be a single line")
	}
	return writeFile(path, []byte(token+"\n"), 0o600)
}
