package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// PartialSuffix marks a file that is still being received. It is renamed to
// its real name only after the whole file has been verified.
const PartialSuffix = ".netload-partial"

// ValidateName checks a file name as it travels in HELLO: a relative path
// with forward slashes that stays inside the receiver's root directory.
//
// The receiver must never trust the sender's name. Anything absolute, anything
// containing "..", and anything not in canonical form is refused outright
// rather than cleaned up, so there is exactly one spelling of every name.
func ValidateName(name string) error {
	switch {
	case name == "":
		return errors.New("name is empty")
	case len(name) > 4096:
		return errors.New("name is too long")
	case !utf8.ValidString(name):
		return errors.New("name is not valid UTF-8")
	case strings.ContainsRune(name, 0):
		return errors.New("name contains a NUL byte")
	case strings.Contains(name, `\`):
		return errors.New("name contains a backslash")
	case strings.HasPrefix(name, "/"):
		return errors.New("name is an absolute path")
	case path.Clean(name) != name:
		return errors.New("name is not in canonical form")
	case strings.HasSuffix(name, PartialSuffix):
		return fmt.Errorf("name ends in %s", PartialSuffix)
	}
	for _, element := range strings.Split(name, "/") {
		if element == ".." || element == "." {
			return fmt.Errorf("name contains %q", element)
		}
	}
	return nil
}

// resolveInRoot turns a validated wire name into a path under root, refusing
// to pass through anything that is not a plain directory or to land on
// anything that is not a plain file. Symbolic links are refused everywhere:
// a link inside root that points outside it would otherwise let a sender
// write anywhere the receiver can.
//
// root must already be absolute with its own symlinks resolved.
func resolveInRoot(root, name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	final := filepath.Join(root, filepath.FromSlash(name))
	if rel, err := filepath.Rel(root, final); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("name escapes the receive directory")
	}

	elements := strings.Split(name, "/")
	current := root
	for i, element := range elements {
		current = filepath.Join(current, element)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			break // nothing here yet, so nothing below it either
		}
		if err != nil {
			return "", errors.New("cannot inspect destination")
		}
		last := i == len(elements)-1
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			return "", errors.New("destination passes through a symbolic link")
		case last && !info.Mode().IsRegular():
			return "", errors.New("destination exists and is not a regular file")
		case !last && !info.IsDir():
			return "", errors.New("destination passes through something that is not a directory")
		}
	}
	return final, nil
}

// ParseTarget splits an scp-style destination, "host:path", into its parts.
// An IPv6 address must be bracketed: "[::1]:path".
func ParseTarget(target string) (host, remotePath string, err error) {
	if strings.HasPrefix(target, "[") {
		end := strings.Index(target, "]:")
		if end < 0 {
			return "", "", fmt.Errorf("destination %q: expected [address]:path", target)
		}
		host, remotePath = target[1:end], target[end+2:]
	} else {
		colon := strings.Index(target, ":")
		if colon < 0 {
			return "", "", fmt.Errorf("destination %q: expected host:path", target)
		}
		host, remotePath = target[:colon], target[colon+1:]
	}
	if host == "" {
		return "", "", fmt.Errorf("destination %q: host is empty", target)
	}
	return host, remotePath, nil
}

// RemoteName works out the name to send for a local file and the path part
// of the destination. Remote paths are always relative to the receiver's
// root directory, so leading slashes are dropped; an empty path or one ending
// in "/" means "keep the local file's name".
func RemoteName(localPath, remotePath string) (string, error) {
	remotePath = strings.TrimLeft(remotePath, "/")
	if remotePath == "" || strings.HasSuffix(remotePath, "/") {
		remotePath += filepath.Base(localPath)
	}
	if err := ValidateName(remotePath); err != nil {
		return "", fmt.Errorf("remote name %q: %w", remotePath, err)
	}
	return remotePath, nil
}

// ResolveDestination works out where a single-file receiver stores its file,
// reading dest the way scp reads the part after "host:". An empty dest, one
// ending in "/" and one that names an existing directory all mean "in that
// directory, under name"; anything else is the file itself. A relative dest
// starts from cwd (the home directory, when run over SSH) and "~/" is the
// home directory. name is the file's own name on the sending side.
//
// This is not the confinement a standing receiver applies to names from the
// wire. The destination here comes from the command line of someone already
// logged in to this machine: it may be anywhere they may write.
func ResolveDestination(dest, name, home, cwd string) (string, error) {
	switch {
	case name == "" || name == "." || name == "..":
		return "", fmt.Errorf("file name %q is not usable", name)
	case strings.ContainsAny(name, "/\x00") || !utf8.ValidString(name) || len(name) > 255:
		return "", fmt.Errorf("file name %q is not usable: give the destination a file name of its own", name)
	case strings.ContainsRune(dest, 0) || !utf8.ValidString(dest):
		return "", errors.New("the destination is not valid text")
	}
	switch {
	case dest == "~":
		dest = home + "/"
	case strings.HasPrefix(dest, "~/"):
		dest = home + dest[1:]
	}
	intoDir := dest == "" || strings.HasSuffix(dest, "/")
	switch {
	case dest == "":
		dest = cwd
	case !filepath.IsAbs(dest):
		dest = filepath.Join(cwd, dest)
	}
	dest = filepath.Clean(dest)
	if !filepath.IsAbs(dest) {
		return "", fmt.Errorf("cannot tell where %q is", dest)
	}
	if !intoDir {
		if info, err := os.Stat(dest); err == nil && info.IsDir() {
			intoDir = true
		}
	}
	if intoDir {
		dest = filepath.Join(dest, name)
	}
	if strings.HasSuffix(dest, PartialSuffix) {
		return "", fmt.Errorf("a destination may not end in %s", PartialSuffix)
	}
	return dest, nil
}

// CheckDestination reports, before any sender connects, why a file could
// not be received at final: the directory is not there, the file already is
// and may not be replaced, or it cannot be written. It leaves an empty
// partial file behind if there was none.
func CheckDestination(final string, overwrite bool) error {
	dir := filepath.Dir(final)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a directory that exists", dir)
	}
	if info, err := os.Lstat(final); err == nil {
		switch {
		case !overwrite:
			return fmt.Errorf("%s already exists (--overwrite replaces it)", final)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s exists and is not a regular file", final)
		}
	}
	partial := final + PartialSuffix
	if info, err := os.Lstat(partial); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is in the way and is not a file", partial)
	}
	f, err := openPartial(partial)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return fmt.Errorf("cannot write in %s: %w", dir, err)
	}
	return f.Close()
}

// RemoveEmptyPartial removes the partial file for final if nothing was ever
// written to it.
func RemoveEmptyPartial(final string) {
	partial := final + PartialSuffix
	if info, err := os.Lstat(partial); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
		os.Remove(partial)
	}
}
