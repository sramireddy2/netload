package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"netload/internal/secure"
	"netload/internal/wire"
)

// How "netload send file host:path" meets its receiver.
//
// It runs the user's own ssh, exactly as scp would, with one command: start
// a one-shot receiver (once.go). Whatever SSH needs in order to log in (keys,
// an agent, a password typed at the prompt, jump hosts, the user's config
// file) is SSH's business and works as it always does. The receiver answers
// with one line, carried back by SSH: a port and a one-time secret. The
// upload then goes straight to that port, encrypted, with each end proving
// to the other that it holds the secret. SSH is no longer involved.

// remoteOptions is what the sender asks of the server.
type remoteOptions struct {
	ssh        []string // the ssh command: program, then any arguments
	host       string   // as the user gave it: a name, user@name, or an alias
	remotePath string   // where netload is on the server
	dest, name string   // the destination as given, and the file's own name
	port       int      // 0: the receiver picks
	overwrite  bool
	noProbes   bool
	retryFor   time.Duration
	logPath    string
}

// shellQuote makes s one word to the shell at the other end, whatever is in
// it. Everything the remote shell is given that came from the user goes
// through here: SSH hands the remote shell a single string, and a file name
// with a space, a quote or a semicolon in it must stay a file name.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// remoteCommand is the command line run on the server.
func remoteCommand(o remoteOptions) string {
	// A leading "~/" in the program's path is left for the remote shell to
	// expand; the rest is quoted like everything else.
	program := shellQuote(o.remotePath)
	if rest, ok := strings.CutPrefix(o.remotePath, "~/"); ok {
		program = "~/" + shellQuote(rest)
	}
	words := []string{program, "recv", "--once", "--name", shellQuote(o.name),
		"--retry-for", shellQuote(o.retryFor.String())}
	if o.port != 0 {
		words = append(words, "--port", strconv.Itoa(o.port))
	}
	if o.overwrite {
		words = append(words, "--overwrite")
	}
	if o.noProbes {
		words = append(words, "--no-probes")
	}
	if o.logPath != "" {
		words = append(words, "--log", shellQuote(o.logPath))
	}
	// "--" ends the flags: a destination that begins with a dash is still a
	// destination.
	words = append(words, "--", shellQuote(o.dest))
	return strings.Join(words, " ")
}

// checkHost refuses a host that SSH would take for an option.
func checkHost(host string) error {
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n") {
		return fmt.Errorf("%q is not a host name", host)
	}
	return nil
}

// startRemote starts a one-shot receiver on the server and returns what it
// announced. SSH's own messages and prompts go to stderr as they come.
func startRemote(o remoteOptions, stderr io.Writer) (announcement, error) {
	var none announcement
	if err := checkHost(o.host); err != nil {
		return none, err
	}
	args := append(append([]string{}, o.ssh[1:]...),
		"-n", // nothing of ours is read by the remote command
		"-T", // no terminal: only the one line is wanted back
		"--", o.host, remoteCommand(o))
	cmd := exec.Command(o.ssh[0], args...)
	cmd.Stderr = stderr
	out, runErr := cmd.Output()

	for _, line := range strings.Split(string(out), "\n") {
		a, ok := parseAnnouncement(line)
		if !ok {
			continue
		}
		if a.Error != "" {
			return none, fmt.Errorf("%s: %s", o.host, a.Error)
		}
		if a.Protocol != wire.Version {
			return none, fmt.Errorf("the netload on %s speaks protocol %d and this one speaks %d: install the same version on both",
				o.host, a.Protocol, wire.Version)
		}
		if raw, err := hex.DecodeString(a.Secret); err != nil || len(raw) < 16 ||
			a.Port < 1 || a.Port > 65535 || a.Path == "" {
			return none, fmt.Errorf("the netload on %s gave an answer that makes no sense", o.host)
		}
		return a, nil
	}

	var exit *exec.ExitError
	switch {
	case runErr == nil:
		return none, fmt.Errorf("the command on %s finished without starting a receiver; is the netload there an older version?", o.host)
	case !errors.As(runErr, &exit):
		return none, fmt.Errorf("cannot run %s: %w (netload starts the receiver through your ssh; --direct reaches a receiver that is already running)",
			o.ssh[0], runErr)
	case exit.ExitCode() == 127:
		return none, fmt.Errorf("netload was not found on %s. Copy it there (\"make static\" builds a single file that needs nothing else) into a directory that SSH commands search, such as /usr/local/bin, or say where it is with --remote-path",
			o.host)
	case exit.ExitCode() == 126:
		return none, fmt.Errorf("%s on %s cannot be run: is it executable, and built for that machine?", o.remotePath, o.host)
	case exit.ExitCode() == 255:
		return none, fmt.Errorf("ssh could not log in to %s (its own message is above)", o.host)
	}
	return none, fmt.Errorf("the netload on %s did not start a receiver (exit status %d); is it an older version?", o.host, exit.ExitCode())
}

// sshHostName asks ssh what machine it would actually connect to for host,
// after its configuration file has had its say: an alias becomes the real
// name. Nothing is contacted. Empty if ssh will not say.
func sshHostName(ssh []string, host string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := append(append([]string{}, ssh[1:]...), "-G", "--", host)
	out, err := exec.CommandContext(ctx, ssh[0], args...).Output()
	if err != nil {
		return ""
	}
	return hostNameFrom(out)
}

func hostNameFrom(config []byte) string {
	for _, line := range bytes.Split(config, []byte("\n")) {
		if key, value, ok := strings.Cut(strings.TrimSpace(string(line)), " "); ok && strings.EqualFold(key, "hostname") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// bareHost drops a "user@" from the front of an SSH destination.
func bareHost(host string) string {
	if at := strings.LastIndex(host, "@"); at >= 0 {
		return host[at+1:]
	}
	return host
}

// reachRemote finds an address at which the receiver just started answers,
// and returns it as host:port.
//
// Two addresses are worth trying. The one SSH itself connected to is the
// server as this machine knows it, which is the right one whenever the
// server sits behind address translation (most cloud machines: the server
// knows itself by a private address that means nothing here). The one the
// server reported is the server as it knows itself, which is the right one
// when the name SSH was given only makes sense to SSH. Trying both is safe:
// whoever answers has to prove it holds the secret that came back through
// SSH, so the wrong machine cannot be mistaken for the right one.
func reachRemote(a announcement, o remoteOptions, reach func(addr, secret string, timeout time.Duration) error) (string, error) {
	var names []string
	add := func(name string) {
		for _, have := range names {
			if have == name {
				return
			}
		}
		if name != "" {
			names = append(names, name)
		}
	}
	add(sshHostName(o.ssh, o.host))
	add(a.Address)
	if len(names) == 0 {
		add(bareHost(o.host))
	}
	port := strconv.Itoa(a.Port)
	var tried []string
	for _, name := range names {
		addr := net.JoinHostPort(name, port)
		err := reach(addr, a.Secret, 5*time.Second)
		if err == nil {
			return addr, nil
		}
		why := err.Error()
		if errors.Is(err, secure.ErrRefused) || errors.Is(err, secure.ErrImpostor) {
			why = "something else answers there"
		}
		tried = append(tried, fmt.Sprintf("%s (%s)", addr, why))
	}
	what := "TCP"
	if a.Probes {
		what = "TCP (the data) and UDP (the latency probes)"
	}
	return "", fmt.Errorf(`the receiver started on %s, but this machine cannot connect to it: tried %s.
Port %d must be open from here to the server for %s; a receiver takes the first free port from %d to %d, or the one named with --port.
A server that can only be reached through a jump host cannot be used yet.
The receiver there exits by itself within a minute`,
		o.host, strings.Join(tried, " and "), a.Port, what, oncePortFirst, oncePortLast)
}
