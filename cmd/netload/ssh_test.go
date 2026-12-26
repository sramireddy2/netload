package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"netload/internal/config"
	"netload/internal/secure"
	"netload/internal/wire"
)

// The test program doubles as the netload command: started with this
// variable set, it runs main and nothing else. That is how the tests below
// run real senders and receivers, the receiver's background half included.
const asCommandEnv = "NETLOAD_TEST_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asCommandEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func needShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs a POSIX shell")
	}
}

// Whatever is in a file name, the remote shell must see it as one word.
func TestShellQuoteSurvivesTheShell(t *testing.T) {
	needShell(t)
	for _, s := range []string{
		"plain", "", "two words", "it's", "'", "''", `a"b`, "a;b", "$(reboot)", "`reboot`", "$HOME",
		"a&b|c>d<e", "*", "~", "-rf", "back\\slash", "new\nline", "tab\there", "ünï cødé", "!history", "#comment",
	} {
		out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q came out of the shell as %q (%v)", s, out, err)
		}
	}
}

// words runs a command line through the shell and returns the arguments the
// program would be started with.
func words(t *testing.T, home, line string) []string {
	t.Helper()
	cmd := exec.Command("sh", "-c", `show() { for word; do printf '%s\0' "$word"; done; }; show `+line)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the shell refused %q: %v", line, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func TestRemoteCommandIsWhatTheServerRuns(t *testing.T) {
	needShell(t)
	o := remoteOptions{remotePath: "netload", dest: "models/", name: "a.bin", retryFor: 11 * time.Minute}
	if got, want := remoteCommand(o), `'netload' recv --once --name 'a.bin' --retry-for '11m0s' -- 'models/'`; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	nasty := remoteOptions{
		remotePath: "~/my tools/netload", dest: "-o'; rm -rf ~; echo '", name: "it's $(x) `y`.bin",
		port: 7431, overwrite: true, noProbes: true, retryFor: 90 * time.Second, logPath: "/tmp/a b.log",
	}
	got := words(t, "/home/someone", remoteCommand(nasty))
	want := []string{"/home/someone/my tools/netload", "recv", "--once", "--name", "it's $(x) `y`.bin",
		"--retry-for", "1m30s", "--port", "7431", "--overwrite", "--no-probes", "--log", "/tmp/a b.log",
		"--", "-o'; rm -rf ~; echo '"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("the shell would run\n  %q\nwant\n  %q", got, want)
	}
}

func TestHostsThatAreNotHosts(t *testing.T) {
	for _, host := range []string{"-oProxyCommand=evil", "-v", "two words", "a\nb"} {
		if _, err := startRemote(remoteOptions{ssh: []string{"false"}, host: host, remotePath: "netload"}, nil); err == nil ||
			!strings.Contains(err.Error(), "not a host name") {
			t.Errorf("host %q: %v", host, err)
		}
	}
}

func TestParseAnnouncement(t *testing.T) {
	var out bytes.Buffer
	sent := announcement{Protocol: wire.Version, Port: 7421, Probes: true, Address: "10.0.0.5",
		Secret: strings.Repeat("ab", 32), Path: "/home/u/a file.bin"}
	sent.print(&out)
	if got, ok := parseAnnouncement(out.String()); !ok || got != sent {
		t.Fatalf("got %+v, %v", got, ok)
	}
	for _, line := range []string{"", "Welcome to the server", "NETLOAD1", "NETLOAD1 not json", "netload1 {}", "x NETLOAD1 {}"} {
		if _, ok := parseAnnouncement(line); ok {
			t.Errorf("%q was taken for an announcement", line)
		}
	}
}

func TestHostNameFromSSHConfig(t *testing.T) {
	out := []byte("user someone\nhostname 203.0.113.9\nport 22\nidentityfile ~/.ssh/id\n")
	if got := hostNameFrom(out); got != "203.0.113.9" {
		t.Fatalf("got %q", got)
	}
	if got := hostNameFrom([]byte("port 22\n")); got != "" {
		t.Fatalf("got %q from a config with no host name", got)
	}
	for in, want := range map[string]string{"host": "host", "me@host": "host", "me@10.0.0.1": "10.0.0.1"} {
		if got := bareHost(in); got != want {
			t.Errorf("bareHost(%q) = %q", in, got)
		}
	}
}

// script writes an executable shell script and returns its path.
func script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReachRemoteTriesWhatSSHUsedThenWhatTheServerSaid(t *testing.T) {
	needShell(t)
	ssh := script(t, "ssh", `echo "hostname public.example"`)
	a := announcement{Port: 7425, Probes: true, Address: "10.0.0.5", Secret: "s"}
	o := remoteOptions{ssh: []string{ssh}, host: "alias"}

	var tried []string
	answerAt := func(good string) func(string, string, time.Duration) error {
		return func(addr, secret string, _ time.Duration) error {
			tried = append(tried, addr)
			switch {
			case addr == good:
				return nil
			case strings.HasPrefix(addr, "public"):
				return secure.ErrImpostor
			}
			return errors.New("connection timed out")
		}
	}
	// A server behind address translation: the name SSH used works.
	if addr, err := reachRemote(a, o, answerAt("public.example:7425")); err != nil || addr != "public.example:7425" {
		t.Fatalf("got %q, %v", addr, err)
	}
	// A name only SSH understands: the server's own address works.
	tried = nil
	addr, err := reachRemote(a, o, answerAt("10.0.0.5:7425"))
	if err != nil || addr != "10.0.0.5:7425" || strings.Join(tried, " ") != "public.example:7425 10.0.0.5:7425" {
		t.Fatalf("got %q, %v after trying %v", addr, err, tried)
	}
	// Neither: the message says what was tried and what has to be open.
	_, err = reachRemote(a, o, answerAt("nowhere"))
	for _, part := range []string{"public.example:7425", "something else answers there", "10.0.0.5:7425",
		"connection timed out", "Port 7425", "TCP", "UDP", "--port"} {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Fatalf("the message does not mention %q:\n%v", part, err)
		}
	}
	// ssh will not say, and the server does not know: the name as given.
	silent := remoteOptions{ssh: []string{script(t, "ssh", "exit 1")}, host: "me@plain.example"}
	tried = nil
	reachRemote(announcement{Port: 7420}, silent, answerAt("x"))
	if strings.Join(tried, " ") != "plain.example:7420" {
		t.Fatalf("tried %v", tried)
	}
}

func TestStartRemoteSaysWhatWentWrong(t *testing.T) {
	needShell(t)
	good := announcement{Protocol: wire.Version, Port: 7420, Secret: strings.Repeat("ab", 32), Path: "/x"}
	var line bytes.Buffer
	good.print(&line)
	cases := []struct{ name, body, want string }{
		{"not installed", "echo 'sh: netload: not found' >&2; exit 127", "was not found on box"},
		{"not runnable", "exit 126", "cannot be run"},
		{"no login", "echo 'Permission denied (publickey).' >&2; exit 255", "could not log in to box"},
		{"an older netload", "echo 'flag provided but not defined: -once' >&2; exit 2", "older version"},
		{"the receiver's own reason", `echo 'NETLOAD1 {"protocol":3,"error":"/x already exists"}'; exit 1`, "box: /x already exists"},
		{"another protocol", `echo 'NETLOAD1 {"protocol":99,"port":7420,"secret":"abababababababababababababababab","path":"/x"}'`, "speaks protocol 99"},
		{"nonsense", `echo 'NETLOAD1 {"protocol":3,"port":0,"secret":"zz","path":"/x"}'`, "makes no sense"},
		{"nothing at all", "exit 0", "without starting a receiver"},
	}
	for _, tc := range cases {
		var shown bytes.Buffer
		_, err := startRemote(remoteOptions{ssh: []string{script(t, "ssh", tc.body)}, host: "box", remotePath: "netload",
			name: "a", retryFor: time.Minute}, &shown)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want something about %q", tc.name, err, tc.want)
		}
	}
	// A login that prints a greeting first is still understood.
	a, err := startRemote(remoteOptions{ssh: []string{script(t, "ssh", "echo 'Welcome!'; echo; cat <<'END'\n"+line.String()+"END\n")},
		host: "box", remotePath: "netload", name: "a", retryFor: time.Minute}, nil)
	if err != nil || a != good {
		t.Fatalf("got %+v, %v", a, err)
	}
	// No ssh on this machine at all.
	_, err = startRemote(remoteOptions{ssh: []string{"/nonexistent/ssh"}, host: "box", remotePath: "netload"}, nil)
	if err == nil || !strings.Contains(err.Error(), "--direct") {
		t.Fatalf("got %v", err)
	}
}

// server is a stand-in for a machine reached over SSH: a home directory, and
// an "ssh" that runs the command it is given there, as a login would.
type server struct {
	t         *testing.T
	home, ssh string
	log       string
	env       []string
}

func newServer(t *testing.T) *server {
	t.Helper()
	needShell(t)
	if runtime.GOOS != "linux" {
		t.Skip("the receiver's background half needs Linux")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s := &server{t: t, home: filepath.Join(dir, "home"), log: filepath.Join(dir, "receiver.log")}
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{s.home, bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// "netload" on the server's PATH.
	if err := os.WriteFile(filepath.Join(bin, "netload"),
		[]byte(fmt.Sprintf("#!/bin/sh\n%s=1 exec %s \"$@\"\n", asCommandEnv, shellQuote(self))), 0o755); err != nil {
		t.Fatal(err)
	}
	s.ssh = filepath.Join(dir, "ssh")
	body := fmt.Sprintf(`#!/bin/sh
while [ "$1" != "--" ]; do
  if [ "$1" = "-G" ]; then echo "hostname 127.0.0.1"; exit 0; fi
  shift
done
cd %s || exit 255
SSH_CONNECTION="127.0.0.1 50000 127.0.0.1 22" HOME=%s PATH=%s:/usr/bin:/bin exec sh -c "$3"
`, shellQuote(s.home), shellQuote(s.home), shellQuote(bin))
	if err := os.WriteFile(s.ssh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	s.env = append(os.Environ(), asCommandEnv+"=1", config.PathEnv+"="+filepath.Join(dir, "settings", "config.toml"),
		"NETLOAD_SSH=", "NETLOAD_CC=", "NETLOAD_REMOTE_PATH=", tokenEnv+"=")
	t.Cleanup(func() {
		// Receivers still waiting belong to this test: make them go.
		exec.Command("pkill", "-f", self+" recv --once-child").Run()
	})
	return s
}

// send runs "netload send" against the server and returns what it printed.
func (s *server) send(args ...string) (stdout, stderr string, err error) {
	s.t.Helper()
	cmd := s.command(args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func (s *server) command(args ...string) *exec.Cmd {
	self, _ := os.Executable()
	cmd := exec.Command(self, append([]string{"send", "--ssh", s.ssh, "--progress", "none", "--remote-log", s.log}, args...)...)
	cmd.Env = s.env
	return cmd
}

func (s *server) logged(t *testing.T, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, _ := os.ReadFile(s.log)
		if strings.Contains(string(got), what) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the receiver never logged %q; its log:\n%s", what, got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func randomSource(t *testing.T, name string, size int) (string, []byte) {
	t.Helper()
	content := make([]byte, size)
	rand.Read(content)
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, content
}

// The whole of "netload send file host:path": log in, start a receiver for
// this one file, upload straight to it, and leave nothing running.
func TestSendOverSSH(t *testing.T) {
	s := newServer(t)
	src, content := randomSource(t, "it's a file; rm -rf x.bin", 400_000)

	stdout, stderr, err := s.send(src, "box:")
	if err != nil {
		t.Fatalf("%v\n%s%s", err, stdout, stderr)
	}
	final := filepath.Join(s.home, filepath.Base(src))
	if got, _ := os.ReadFile(final); !bytes.Equal(got, content) {
		t.Fatalf("the file did not arrive intact at %s", final)
	}
	if !strings.Contains(stdout, "box:"+final) || !strings.Contains(stdout, "encrypted, verified") {
		t.Fatalf("unexpected report:\n%s", stdout)
	}
	// The receiver knows the sender heard, and has gone.
	s.logged(t, "the file is in place and the sender knows: done")
	if entries, _ := os.ReadDir(s.home); len(entries) != 1 {
		t.Fatalf("%d things in the home directory, want only the file", len(entries))
	}

	// Again: the file is there, and the sender is told so by the server
	// before anything is sent.
	_, stderr, err = s.send(src, "box:")
	if err == nil || !strings.Contains(stderr, "already exists") {
		t.Fatalf("a second upload: %v\n%s", err, stderr)
	}
	// Into a directory, under another name, replacing what is there.
	os.Mkdir(filepath.Join(s.home, "sub dir"), 0o755)
	os.WriteFile(filepath.Join(s.home, "sub dir", "n.bin"), []byte("old"), 0o644)
	if _, stderr, err = s.send("--overwrite", src, "box:sub dir/n.bin"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(s.home, "sub dir", "n.bin")); !bytes.Equal(got, content) {
		t.Fatal("the file was not replaced")
	}
	// A directory that is not there.
	_, stderr, err = s.send(src, "box:nowhere/n.bin")
	if err == nil || !strings.Contains(stderr, "not a directory") {
		t.Fatalf("a missing directory: %v\n%s", err, stderr)
	}
	// What makes no sense is refused before any receiver is started.
	for _, bad := range [][]string{{"--token", "x"}, {"--cc", "nosuchthing"}} {
		before, _ := os.ReadFile(s.log)
		if _, _, err := s.send(append(bad, src, "box:other.bin")...); err == nil {
			t.Fatalf("%v was accepted", bad)
		}
		if after, _ := os.ReadFile(s.log); len(after) != len(before) {
			t.Fatalf("%v started a receiver before failing", bad)
		}
	}
}

// Interrupted, then run again: the receiver that was waiting is told to go,
// the next one finds what arrived, and only the rest is sent.
func TestSendOverSSHContinuesAfterAnInterrupt(t *testing.T) {
	s := newServer(t)
	src, content := randomSource(t, "big.bin", 1_500_000)
	partial := filepath.Join(s.home, "big.bin.netload-partial")

	first := s.command("--rate", "2mbit", src, "box:")
	var errOut bytes.Buffer
	first.Stderr = &errOut
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if info, err := os.Stat(partial); err == nil && info.Size() > 200_000 {
			break
		}
		if time.Now().After(deadline) {
			first.Process.Kill()
			t.Fatalf("nothing arrived; the sender said:\n%s", errOut.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	first.Process.Signal(syscall.SIGINT)
	err := first.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 130 || !strings.Contains(errOut.String(), "run the same command again") {
		t.Fatalf("interrupted sender: %v\n%s", err, errOut.String())
	}
	s.logged(t, "the sender has given up")
	info, err := os.Stat(partial)
	if err != nil || info.Size() == 0 || info.Size() >= int64(len(content)) {
		t.Fatalf("partial file after the interrupt: %v, %v", info, err)
	}

	stdout, stderr, err := s.send(src, "box:")
	if err != nil {
		t.Fatalf("%v\n%s%s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "continued an interrupted upload") {
		t.Fatalf("the second run did not continue:\n%s", stdout)
	}
	if got, _ := os.ReadFile(filepath.Join(s.home, "big.bin")); !bytes.Equal(got, content) {
		t.Fatal("the file did not arrive intact")
	}
	if _, err := os.Stat(partial); err == nil {
		t.Fatal("the partial file is still there")
	}
}

func TestTokenNew(t *testing.T) {
	path := isolate(t)
	var out bytes.Buffer
	if err := runConfig([]string{"token", "new"}, &out); err != nil {
		t.Fatal(err)
	}
	token, err := config.ReadToken(config.TokenPath(path))
	if err != nil || len(token) < 40 {
		t.Fatalf("token of %d characters, %v", len(token), err)
	}
	if strings.Contains(out.String(), token) {
		t.Fatal("the new token was printed")
	}
	if !strings.Contains(out.String(), "scp") {
		t.Fatalf("no word on how to get it to the other machine:\n%s", out.String())
	}
	// A second one would lock the other machine out: refused.
	if err := runConfig([]string{"token", "new"}, &out); err == nil {
		t.Fatal("an existing token was replaced without a word")
	}
	if again, _ := config.ReadToken(config.TokenPath(path)); again != token {
		t.Fatal("the token changed")
	}
	// Two new tokens are never the same.
	os.Remove(config.TokenPath(path))
	if err := runConfig([]string{"token", "new"}, &out); err != nil {
		t.Fatal(err)
	}
	if other, _ := config.ReadToken(config.TokenPath(path)); other == token || other == "" {
		t.Fatal("the same token twice")
	}
}
