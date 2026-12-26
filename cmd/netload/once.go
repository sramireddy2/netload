package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"netload/internal/probe"
	"netload/internal/transfer"
	"netload/internal/wire"
)

// A one-shot receiver is what "netload send file host:path" starts on the
// server, through SSH:
//
//	ssh host netload recv --once --name file -- path
//
// It works out where the file goes, makes a secret that exists only for
// this one upload, opens a port, and prints one line saying where it is
// listening and what the secret is. That line travels back through SSH,
// which is what makes the secret safe to send. Then it lets go of SSH: the
// upload goes directly from sender to receiver, and outlives the SSH session
// (and the sender's network changing under it). It exits when the file has
// arrived and been verified, or when no sender has shown up for a while.

const (
	// The line a one-shot receiver prints starts with this.
	announcePrefix = "NETLOAD1 "

	// A one-shot receiver takes the first free port in this range: twenty
	// ports to open in a firewall, once.
	oncePortFirst = 7420
	oncePortLast  = 7439

	// A sender that started a receiver connects to it within moments. One
	// that has not after this long is not coming.
	onceFirstWithin = time.Minute
)

// announcement is what a one-shot receiver tells the sender that started it.
type announcement struct {
	// Protocol is the wire protocol the receiver speaks.
	Protocol int `json:"protocol"`
	// Port is the port it listens on, TCP for the data and, if Probes, UDP
	// for echo probes.
	Port   int  `json:"port,omitempty"`
	Probes bool `json:"probes,omitempty"`
	// Address is the server's own address as the SSH connection reached it,
	// which is the only address the receiver listens on. Empty if unknown.
	Address string `json:"address,omitempty"`
	// Secret is the one-time secret, in hexadecimal.
	Secret string `json:"secret,omitempty"`
	// Path is where the file will be stored.
	Path string `json:"path,omitempty"`
	// Error, if set, is why there is no receiver; nothing else is set.
	Error string `json:"error,omitempty"`
}

func (a announcement) print(w io.Writer) {
	body, _ := json.Marshal(a)
	fmt.Fprintf(w, "%s%s\n", announcePrefix, body)
}

// parseAnnouncement finds the announcement in a line of the remote
// command's output. Anything else a login prints is not one.
func parseAnnouncement(line string) (announcement, bool) {
	var a announcement
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), announcePrefix)
	if !ok || json.Unmarshal([]byte(rest), &a) != nil {
		return a, false
	}
	return a, true
}

// onceConfig is what the receiver that stays behind is told by the one that
// started it, over a pipe: never on a command line, where the secret would
// show in the process list.
type onceConfig struct {
	Path      string        `json:"path"`
	Secret    string        `json:"secret"`
	Overwrite bool          `json:"overwrite"`
	Probes    bool          `json:"probes"`
	IdleFor   time.Duration `json:"idle_for"`
	Log       string        `json:"log,omitempty"`
}

type onceOptions struct {
	dest, name string
	port       int // 0: the first free one in the range
	overwrite  bool
	noProbes   bool
	retryFor   time.Duration
	logPath    string
}

// errAnnounced marks a failure that has already been told to the sender in
// an announcement, and needs no second message.
var errAnnounced = errors.New("the receiver could not start")

// runRecvOnce starts a one-shot receiver and returns once it is listening
// and announced. The receiver itself is another process, left behind.
func runRecvOnce(o onceOptions) error {
	a, err := startOnce(o)
	if err != nil {
		announcement{Protocol: wire.Version, Error: err.Error()}.print(os.Stdout)
		return errAnnounced
	}
	a.print(os.Stdout)
	return nil
}

// sshServerAddress is this machine's address as the SSH connection that
// started the command reached it, or "" when not started over SSH.
func sshServerAddress() string {
	fields := strings.Fields(os.Getenv("SSH_CONNECTION"))
	if len(fields) != 4 {
		return ""
	}
	if ip := net.ParseIP(strings.SplitN(fields[2], "%", 2)[0]); ip == nil {
		return ""
	}
	return fields[2]
}

// listenOnce opens the data port and, unless told not to, the echo port of
// the same number.
func listenOnce(address string, port int, probes bool) (*net.TCPListener, *net.UDPConn, error) {
	ports := []int{port}
	if port == 0 {
		ports = ports[:0]
		for p := oncePortFirst; p <= oncePortLast; p++ {
			ports = append(ports, p)
		}
	}
	var firstErr error
	// Both ports if possible. A machine where no echo port can be had still
	// gets its file: the sender then steers by the data connection alone.
	for _, withProbes := range []bool{probes, false} {
		for _, p := range ports {
			at := net.JoinHostPort(address, strconv.Itoa(p))
			l, err := net.Listen("tcp", at)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			tcp := l.(*net.TCPListener)
			if !withProbes {
				return tcp, nil, nil
			}
			udp, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(tcp.Addr().(*net.TCPAddr).AddrPort()))
			if err == nil {
				return tcp, udp, nil
			}
			tcp.Close()
		}
		if !probes {
			break
		}
	}
	if port != 0 {
		return nil, nil, fmt.Errorf("port %d is not free on the server: %v", port, firstErr)
	}
	return nil, nil, fmt.Errorf("no port from %d to %d is free on the server: %v", oncePortFirst, oncePortLast, firstErr)
}

func startOnce(o onceOptions) (announcement, error) {
	var none announcement
	home, err := os.UserHomeDir()
	if err != nil {
		return none, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return none, err
	}
	final, err := transfer.ResolveDestination(o.dest, o.name, home, cwd)
	if err != nil {
		return none, err
	}
	if err := transfer.CheckDestination(final, o.overwrite); err != nil {
		return none, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return none, err
	}
	secret := hex.EncodeToString(raw[:])

	address := sshServerAddress()
	tcp, udp, err := listenOnce(address, o.port, !o.noProbes)
	if err != nil {
		transfer.RemoveEmptyPartial(final)
		return none, err
	}
	defer tcp.Close()
	if udp != nil {
		defer udp.Close()
	}

	// The receiver proper is this program again, started in a session of its
	// own so that it outlives this one, with nothing of SSH's left open (or
	// SSH would wait for it). It inherits the sockets, already listening:
	// a sender that connects before it is ready simply waits a moment.
	if err := leaveBehind(tcp, udp, onceConfig{
		Path: final, Secret: secret, Overwrite: o.overwrite, Probes: udp != nil,
		IdleFor: o.retryFor, Log: o.logPath,
	}); err != nil {
		transfer.RemoveEmptyPartial(final)
		return none, fmt.Errorf("the receiver did not start: %w", err)
	}
	return announcement{
		Protocol: wire.Version,
		Port:     tcp.Addr().(*net.TCPAddr).Port,
		Probes:   udp != nil,
		Address:  address,
		Secret:   secret,
		Path:     final,
	}, nil
}

// leaveBehind starts the receiver that stays, hands it its sockets and its
// settings, and waits for it to say it is serving.
func leaveBehind(tcp *net.TCPListener, udp *net.UDPConn, cfg onceConfig) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	settingsRead, settingsWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer settingsRead.Close()
	defer settingsWrite.Close()
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readyRead.Close()
	defer readyWrite.Close()
	tcpFile, err := tcp.File()
	if err != nil {
		return err
	}
	defer tcpFile.Close()

	// File descriptors 3, 4, 5 and, with probes, 6 in the child.
	cmd := exec.Command(self, "recv", "--once-child")
	cmd.ExtraFiles = []*os.File{settingsRead, readyWrite, tcpFile}
	if udp != nil {
		udpFile, err := udp.File()
		if err != nil {
			return err
		}
		defer udpFile.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, udpFile)
	}
	cmd.SysProcAttr = detached()
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := json.NewEncoder(settingsWrite).Encode(cfg); err != nil {
		cmd.Process.Kill()
		return err
	}
	settingsWrite.Close()
	readyWrite.Close()

	answer := make(chan string, 1)
	go func() {
		said, _ := io.ReadAll(io.LimitReader(readyRead, 4096))
		answer <- strings.TrimSpace(string(said))
	}()
	select {
	case said := <-answer:
		if said != "ready" {
			if said == "" {
				said = "it exited without a word"
			}
			return errors.New(said)
		}
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		return errors.New("it did not answer")
	}
	return cmd.Process.Release()
}

// runRecvOnceChild is the receiver that stays behind.
func runRecvOnceChild() error {
	settings, ready := os.NewFile(3, "settings"), os.NewFile(4, "ready")
	fail := func(err error) error {
		fmt.Fprintln(ready, err)
		ready.Close()
		return err
	}
	var cfg onceConfig
	if err := json.NewDecoder(settings).Decode(&cfg); err != nil {
		return fail(fmt.Errorf("reading its settings: %w", err))
	}
	settings.Close()
	listener, err := net.FileListener(os.NewFile(5, "tcp"))
	if err != nil {
		return fail(err)
	}
	receiver, err := transfer.NewFileReceiver(cfg.Path, cfg.Secret, cfg.Overwrite)
	if err != nil {
		return fail(err)
	}
	logger := log.New(io.Discard, "", log.LstdFlags)
	if cfg.Log != "" {
		if f, err := os.OpenFile(cfg.Log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
			defer f.Close()
			logger.SetOutput(f)
		}
	}
	receiver.Logf = logger.Printf
	if cfg.Probes {
		conn, err := net.FilePacketConn(os.NewFile(6, "udp"))
		if udp, ok := conn.(*net.UDPConn); err == nil && ok {
			receiver.Probes = probe.NewResponder(udp)
			go receiver.Probes.Serve()
		}
	}
	signal.Ignore(syscall.SIGHUP)
	logger.Printf("one-shot receiver for %s on %s, waiting up to %v", cfg.Path, listener.Addr(), onceFirstWithin)
	go receiver.Serve(listener)
	fmt.Fprintln(ready, "ready")
	ready.Close()

	started := time.Now()
	for {
		time.Sleep(200 * time.Millisecond)
		a := receiver.Activity()
		if a.Open > 0 {
			continue
		}
		if a.Delivered && a.Acknowledged {
			logger.Printf("the file is in place and the sender knows: done")
			break
		}
		if a.Abandoned {
			logger.Printf("the sender has given up: done")
			break
		}
		// Nobody connected. Before the first sender, that means the port
		// cannot be reached. After it, the sender may be reconnecting, or
		// coming back for a verdict it did not hear: wait as long as it
		// would keep trying.
		since, limit := started, onceFirstWithin
		if !a.Last.IsZero() {
			since, limit = a.Last, max(cfg.IdleFor, onceFirstWithin)
		}
		if time.Since(since) > limit {
			logger.Printf("no sender for %v: giving up", limit)
			break
		}
	}
	listener.Close()
	if a := receiver.Activity(); !a.Delivered {
		transfer.RemoveEmptyPartial(cfg.Path)
	}
	return nil
}
