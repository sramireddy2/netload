// Command netload sends files without hurting the latency of other traffic.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"netload/core"
	"netload/internal/probe"
	"netload/internal/transfer"
	"netload/internal/tui"
)

const (
	version  = "0.1.0-dev"
	tokenEnv = "NETLOAD_TOKEN"
	// The shortest token a standing receiver accepts.
	minTokenLen = 16
)

// checkCongestionName accepts what could be the name of a congestion
// control algorithm; the kernel decides whether it is one.
func checkCongestionName(name string) error {
	if len(name) > 15 {
		return errors.New("too long to be the name of an algorithm")
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return errors.New("expected a name such as bbr or cubic")
		}
	}
	return nil
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `netload - keep background transfers from hurting interactive traffic

Usage:
  netload send [flags] <file> <host:path>   upload a file to a machine you can ssh to
  netload recv [flags] --dir <directory>    keep a receiver running, for send --direct
  netload config                            show your settings and where each comes from
  netload config set <setting> <value>      keep a setting in your settings file
  netload version                           print versions
  netload help                              show this help

Run "netload send -h", "netload recv -h" or "netload config -h" for more.
Flags come before the file and destination.

"netload send file host:path" works like scp: it logs in to host with your
own ssh, starts a receiver there for this one file, and uploads straight to
it. netload must be installed on host, and one port from %d to %d must be
open between the two machines (TCP for the data, UDP for latency probes).

An upload that is interrupted leaves what arrived on the receiver; run the
same command again and it continues from there.

Everything netload sends is encrypted, and each end proves to the other
that it is the one that was asked for. With "send --direct" and "recv" that
proof is a token both sides hold: from --token, the %s environment
variable, or your token file ("netload config token new" makes one).
`, oncePortFirst, oncePortLast, tokenEnv)
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "send":
		err = runSend(os.Args[2:])
	case "recv":
		err = runRecv(os.Args[2:])
	case "config":
		err = runConfig(os.Args[2:], os.Stdout)
	case "version", "--version":
		fmt.Printf("netload %s (core ABI %d)\n", version, core.ABIVersion())
	case "help", "-h", "--help":
		usage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "netload: unknown command %q\n\n", os.Args[1])
		usage(os.Stderr)
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if errors.Is(err, errAnnounced) {
		os.Exit(1) // the sender that asked has been told why, in its own words
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "netload: %v\n", err)
		os.Exit(1)
	}
}

func runSend(args []string) error {
	// Settings come from the settings file and the environment; a flag
	// given here overrides both.
	set, err := loadSettings()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("netload send", flag.ContinueOnError)
	direct := fs.Bool("direct", false, "do not use ssh: send to a receiver that is already running on the host (\"netload recv\"), which holds the same token")
	port := fs.Int("port", set.port(), "with --direct, the receiver's port. Otherwise the port the receiver should open, if you name one (default: the first free port from 7420 to 7439)")
	overwrite := fs.Bool("overwrite", false, "replace the file if it already exists on the host (with --direct, the receiver decides)")
	remotePath := fs.String("remote-path", set.get("remote-path"), "where netload is on the host, if ssh commands there do not find it")
	sshCommand := fs.String("ssh", set.get("ssh"), "the ssh command to start the receiver with, such as \"ssh -p 2222\"")
	remoteLog := fs.String("remote-log", "", "have the receiver on the host append what it does to this file there")
	cc := fs.String("cc", set.get("cc"), "congestion control algorithm to ask this machine's kernel for on the upload, such as bbr or cubic (default: the system's)")
	rate := fs.String("rate", set.get("rate"), "never send faster than this, e.g. 16mbit (default: no ceiling)")
	budget := fs.Duration("budget", set.duration("budget"), "latency netload may add for other traffic; it sends as fast as it can within this")
	crowded := fs.String("crowded", set.get("crowded"), "while other traffic keeps the link's queue full: hold (keep a share of the link; back to speed seconds after it stops) or yield (slow right down until it stops)")
	fixed := fs.Bool("fixed", false, "do not adapt: hold --rate exactly, or send without limit if --rate is not given")
	pacing := fs.String("pacing", string(transfer.DefaultPacing), "how to hold the rate: user, kernel or both")
	token := fs.String("token", "", "with --direct: the token the receiver holds (default: $"+tokenEnv+", then your token file)")
	progress := fs.String("progress", set.get("progress"), "what to show while sending: dash (a panel redrawn in place), plain (a line every few seconds), none, or auto (dash on a terminal, none otherwise)")
	retryFor := fs.Duration("retry-for", set.duration("retry-for"), "if the connection is lost, keep reconnecting and continuing for this long without progress; 0 gives up at once")
	noResume := fs.Bool("no-resume", false, "send the whole file even if the receiver holds the start of it from an interrupted upload")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	telemetryPath := fs.String("telemetry", "", "write every measurement to this file as JSON lines")
	noProbes := fs.Bool("no-probes", false, "do not send UDP echo probes to measure latency")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: netload send [flags] <file> <host:path>")
		fmt.Fprintln(fs.Output(), "\nThe destination reads as it does for scp: host is anything your ssh accepts")
		fmt.Fprintln(fs.Output(), "(a name, user@name, an alias from your ssh configuration), and the path is")
		fmt.Fprintln(fs.Output(), "relative to your home directory there. End it with / (or leave it empty) to")
		fmt.Fprintln(fs.Output(), "keep the file's own name.")
		fmt.Fprintln(fs.Output(), "\nWith --direct the host is an address, and the path is relative to the")
		fmt.Fprintln(fs.Output(), "directory the receiver there was started with.\n\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errors.New("send needs a file and a destination")
	}
	mode, err := tui.ParseMode(*progress)
	if err != nil {
		return err
	}
	if *retryFor < 0 {
		return fmt.Errorf("--retry-for %v: must not be negative", *retryFor)
	}
	if err := checkCongestionName(*cc); err != nil {
		return fmt.Errorf("--cc %q: %w", *cc, err)
	}
	if *cc != "" {
		if err := transfer.CheckCongestion(*cc); err != nil {
			return fmt.Errorf("--cc %s: %w", *cc, err)
		}
	}

	local := fs.Arg(0)
	host, dest, err := transfer.ParseTarget(fs.Arg(1))
	if err != nil {
		return err
	}
	// Before anything is started anywhere: is there a file to send?
	if info, err := os.Stat(local); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", local)
	}
	pace, err := transfer.ParsePacing(*pacing)
	if err != nil {
		return err
	}
	var rateBps uint64
	if *rate != "" {
		if rateBps, err = transfer.ParseRate(*rate); err != nil {
			return err
		}
	}
	budgetSet, crowdedSet, portSet := false, false, false
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		budgetSet = budgetSet || f.Name == "budget"
		crowdedSet = crowdedSet || f.Name == "crowded"
		portSet = portSet || f.Name == "port"
		given[f.Name] = true
	})
	if *fixed && budgetSet {
		return errors.New("--budget has no effect with --fixed: a fixed rate is not adjusted")
	}
	if *fixed && crowdedSet {
		return errors.New("--crowded has no effect with --fixed: a fixed rate is not adjusted")
	}
	if *crowded != "yield" && *crowded != "hold" {
		return fmt.Errorf("--crowded %q: must be yield or hold", *crowded)
	}
	if *budget < time.Millisecond || *budget > 10*time.Second {
		return fmt.Errorf("--budget %v: must be between 1ms and 10s", *budget)
	}

	// Where the file goes, and what proves each end to the other.
	var addr, secret, name, shown string
	// A receiver started for this upload waits for this sender to come
	// back. If the sender stops for good, it is told so, or it would sit
	// there for as long as it was asked to wait.
	release := func(why string) {}
	if *direct {
		for _, flagName := range []string{"overwrite", "remote-path", "ssh", "remote-log"} {
			if given[flagName] {
				return fmt.Errorf("--%s has no effect with --direct: no receiver is started", flagName)
			}
		}
		if secret, err = findToken(*token, set.path); err != nil {
			return err
		}
		if name, err = transfer.RemoteName(local, dest); err != nil {
			return err
		}
		addr, shown = net.JoinHostPort(host, strconv.Itoa(*port)), host+":"+name
	} else {
		if given["token"] {
			return errors.New("--token is for --direct: over ssh, the receiver makes a secret for this one upload")
		}
		ssh := strings.Fields(*sshCommand)
		if len(ssh) == 0 || *remotePath == "" {
			return errors.New("--ssh and --remote-path must not be empty")
		}
		remote := remoteOptions{
			ssh: ssh, host: host, remotePath: *remotePath, dest: dest, name: filepath.Base(local),
			overwrite: *overwrite, noProbes: *noProbes, logPath: *remoteLog,
			// The receiver waits for a sender that has gone quiet as long
			// as the sender would keep trying to come back.
			retryFor: *retryFor + time.Minute,
		}
		if portSet {
			remote.port = *port
		}
		announced, err := startRemote(remote, os.Stderr)
		if err != nil {
			return err
		}
		if addr, err = reachRemote(announced, remote, transfer.Reach); err != nil {
			return err
		}
		secret, shown = announced.Secret, host+":"+announced.Path
		release = func(why string) { transfer.Abandon(addr, secret, why, 2*time.Second) }
		// The receiver stores the file where it was started for. The name
		// on the wire is only a label.
		if name = filepath.Base(announced.Path); transfer.ValidateName(name) != nil {
			name = "upload"
		}
	}

	opts := transfer.SendOptions{
		Addr:             addr,
		Token:            secret,
		LocalPath:        local,
		RemoteName:       name,
		Congestion:       *cc,
		RateBps:          rateBps,
		Adaptive:         !*fixed,
		Budget:           *budget,
		YieldWhenCrowded: *crowded == "yield",
		Pacing:           pace,
		NoResume:         *noResume,
		RetryFor:         *retryFor,
		Measure:          transfer.MeasureOptions{TelemetryPath: *telemetryPath, NoProbes: *noProbes},
	}

	// The display draws on standard error, so that standard output carries
	// only the result. If the command is interrupted the display is taken
	// down first, or the terminal would be left without its cursor.
	display := tui.New(mode, os.Stderr, fmt.Sprintf("%s → %s", local, shown))
	if display != nil {
		opts.OnStatus, opts.OnEvent = display.Status, display.Event
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-interrupted
		if display != nil {
			display.Close()
		}
		fmt.Fprintln(os.Stderr, "netload: interrupted. What arrived is kept on the receiver: run the same command again to continue.")
		release("interrupted")
		os.Exit(130)
	}()

	result, err := transfer.Send(opts)
	if display != nil {
		display.Close()
	}
	if err != nil {
		release("failed")
		return err
	}
	if result.Warning != "" {
		fmt.Fprintf(os.Stderr, "netload: warning: %s\n", result.Warning)
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	fmt.Printf("sent %s to %s: %d bytes in %.1fs (%.2f Mbit/s), encrypted, verified\n",
		local, shown, result.Bytes, result.Seconds, result.RateBps/1e6)
	if result.ResumedFrom > 0 {
		fmt.Printf("continued an interrupted upload: the receiver already held %s, which was checked against this file, not sent again\n",
			transfer.FormatBytes(result.ResumedFrom))
	}
	if n := result.Connections - 1; n > 0 {
		again := result.FileBytesSent - (result.Bytes - result.ResumedFrom)
		fmt.Printf("the connection was lost %d time%s; netload reconnected and continued (%s had to be sent twice)\n",
			n, plural(n), transfer.FormatBytes(max(again, 0)))
	}
	if c := result.Control; c != nil {
		cuts := c.Cuts + c.LossCuts + c.Backoffs
		fmt.Printf("rate adapted to a %s latency budget: peaked at %.2f Mbit/s, cut %d time%s",
			time.Duration(c.BudgetMs*float64(time.Millisecond)), float64(c.PeakRateBps)/1e6, cuts, plural(cuts))
		if c.LossCuts > 0 {
			fmt.Printf(" (%d for packet loss)", c.LossCuts)
		}
		if c.Signal == "tcp" {
			fmt.Print("; steered by the data connection's own round trip (no echo probes)")
		}
		fmt.Println()
		if c.Rebases > 0 {
			fmt.Printf("the path's own delay changed %d time%s during the transfer; netload measured it afresh each time\n",
				c.Rebases, plural(c.Rebases))
		}
		if c.HeldSeconds >= 1 {
			fmt.Printf("other traffic kept the link's queue full for %.0fs; netload held its rate through it (--crowded yield slows right down instead)\n",
				c.HeldSeconds)
		}
		if c.Noisy {
			fmt.Printf("this path's delay is noisy (about %.0f ms from one probe to the next): netload may have sent slower than the link allows\n",
				c.ProbeJitterMs)
		}
	}
	if d := result.Delay; d != nil {
		// Prefer the probes: they show what other traffic experienced.
		if s := d.Probe; s != nil {
			fmt.Printf("latency added for other traffic while sending: typically %.1f ms, 95%% of the time under %.1f ms (echo probes, baseline %.1f ms)\n",
				s.AddedP50Ms, s.AddedP95Ms, s.BaselineMs)
		} else if s := d.TCP; s != nil {
			fmt.Printf("latency added on this connection while sending: typically %.1f ms, 95%% of the time under %.1f ms (baseline %.1f ms; no echo probes)\n",
				s.AddedP50Ms, s.AddedP95Ms, s.BaselineMs)
		}
	}
	return nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func runRecv(args []string) error {
	set, err := loadSettings()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("netload recv", flag.ContinueOnError)
	listen := fs.String("listen", fmt.Sprintf(":%d", set.port()), "address to listen on")
	dir := fs.String("dir", "", "directory to receive files into (required)")
	token := fs.String("token", "", "the token senders must hold (default: $"+tokenEnv+", then your token file)")
	overwrite := fs.Bool("overwrite", false, "allow replacing existing files")
	noProbes := fs.Bool("no-probes", false, "do not answer UDP echo probes (no UDP port is opened)")
	once := fs.Bool("once", false, "receive one file and exit: what \"netload send\" runs on the host through ssh. Takes the destination as an argument, prints where it listens and a one-time secret, and carries on in the background")
	onceChild := fs.Bool("once-child", false, "(internal) the background half of --once")
	name := fs.String("name", "", "with --once: the file's own name, used when the destination is a directory")
	port := fs.Int("port", 0, "with --once: the port to open (default: the first free port from 7420 to 7439)")
	retryFor := fs.Duration("retry-for", set.duration("retry-for"), "with --once: how long to wait for a sender that went quiet to come back")
	logPath := fs.String("log", "", "with --once: append what happens to this file")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: netload recv [flags] --dir <directory>")
		fmt.Fprintln(fs.Output(), "       netload recv --once [flags] [--] [destination]\n\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *onceChild {
		return runRecvOnceChild()
	}
	if *once {
		if fs.NArg() > 1 || *dir != "" || *token != "" {
			announcement{Error: "this netload does not understand what it was asked: is it a different version from the sender's?"}.print(os.Stdout)
			return errAnnounced
		}
		if *port < 0 || *port > 65535 || *retryFor < 0 {
			announcement{Error: "the port or the retry time asked for makes no sense"}.print(os.Stdout)
			return errAnnounced
		}
		return runRecvOnce(onceOptions{dest: fs.Arg(0), name: *name, port: *port,
			overwrite: *overwrite, noProbes: *noProbes, retryFor: *retryFor, logPath: *logPath})
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *dir == "" {
		return errors.New("--dir is required")
	}
	secret, err := findToken(*token, set.path)
	if err != nil {
		return err
	}
	// The token is all that stands between this port and anyone who can
	// reach it. A short one can be guessed by someone able to intercept a
	// sender's connections.
	if len(secret) < minTokenLen {
		return fmt.Errorf("the token is %d characters long and a receiver needs at least %d: \"netload config token new\" makes a good one",
			len(secret), minTokenLen)
	}

	receiver, err := transfer.NewReceiver(*dir, secret, *overwrite)
	if err != nil {
		return err
	}
	receiver.Logf = log.Printf
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Printf("receiving into %s on %s (encrypted; senders must hold the token)", *dir, listener.Addr())
	if !*noProbes {
		// The echo responder shares the TCP listener's address and port number.
		udpAddr := net.UDPAddrFromAddrPort(listener.Addr().(*net.TCPAddr).AddrPort())
		if udp, err := net.ListenUDP("udp", udpAddr); err != nil {
			log.Printf("echo probes disabled: %v", err)
		} else {
			receiver.Probes = probe.NewResponder(udp)
			go func() {
				if err := receiver.Probes.Serve(); err != nil {
					log.Printf("echo responder stopped: %v", err)
				}
			}()
			log.Printf("answering echo probes on UDP %s (only for transfers in progress)", udp.LocalAddr())
		}
	}
	return receiver.Serve(listener)
}
