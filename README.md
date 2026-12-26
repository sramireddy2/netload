# netload — Adaptive network optimizer for your laptop

Imagine you're uploading a dataset to a remote GPU instance, downloading model weights, syncing files, or pushing a large repository while simultaneously:

- Using SSH.
- Attending a video interview.
- Using Claude Code.
- Working through VS Code Remote.
- Making API requests.

Your internet connection becomes noticeably less responsive because a large transfer is competing with interactive traffic.

netload automatically adjusts managed background transfers to preserve interactive network responsiveness.

## Everyday usage

```bash
netload run -- rsync -av dataset/ server:/research/
```

Or use its built-in transfer client:

```bash
netload send model.pt research-server:/models/
```

The first version focuses on the built-in uploader, where netload has direct control over the transmission rate.

You configure your preference:

```bash
netload config set budget 15ms
```

The system continuously estimates network congestion and maximizes transfer throughput while targeting that additional latency budget.

## Building

netload targets Linux; on Windows, build inside WSL. It needs Go 1.22+, a C++17 compiler, CMake and make.

```bash
make test    # C++ core tests, then go vet and go test
make         # builds ~/.cache/netload-build/bin/netload
make static  # builds netload-static beside it: one file that needs nothing installed, to copy to a server
```

See [PLAN.md](PLAN.md) for the design and milestones, and [bench/README.md](bench/README.md) for the test bench that measures latency and throughput on an emulated link.

## What works today

File transfer that chooses its own rate: netload measures the delay its upload adds for other traffic and sends as fast as it can while keeping that delay within a budget, 15 ms unless told otherwise. On the test bench's 20 Mbit/s link it carries about 94% of what the link can, for 14 ms of added delay at the 95th percentile; an unthrottled upload adds about 190 ms. It also copes when conditions change mid-transfer: the link halving and returning (back to speed in about 3 s), a competing upload, a second netload transfer (the two settle near half the link each), a route that gets longer, 1% random packet loss, and up to 20 ms of jitter. See "Random loss, sharing and recovery" in [PLAN.md](PLAN.md), including what it does not handle well: jitter of 30 ms or more makes it crawl, and the opening ramp overshoots once (about 40 ms for half a second, more on slow links and long paths).

An upload that is interrupted carries on where it stopped. If the connection is lost, netload reconnects by itself and continues from what the receiver already holds; if the command is killed, or the receiver restarts, running the same command again does the same. Nothing is taken on trust: the receiver says how many bytes it holds and their SHA-256, and the sender continues only if its own file starts with exactly those bytes. While it runs on a terminal, netload shows a small dashboard: progress, the rate, the delay it is adding against the budget, and what it is doing and why.

```
netload  model.pt → server:models/model.pt
[█████████████████████░░░░░░░░░░░░░]  62%  1.57 GB of 2.50 GB  6m 47s left

rate    18.3 Mbit/s    ██████████████████████████████  peak 18.3 Mbit/s
delay   +12 of 15 ms   ▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄  95% under 12 ms

state   steady: as fast as the 15 ms budget allows

12:04:20  cut to 16.8 Mbit/s: added delay reached 11 ms
```

```bash
# To any machine you can ssh to, the way scp works. netload must be installed there too.
netload send model.pt server:models/                  # adapts to a 15 ms budget
netload send --budget 30ms model.pt server:models/    # trade more delay for more speed
netload send --rate 16mbit model.pt server:models/    # adapt, but never above 16 Mbit/s
netload send --fixed --rate 16mbit model.pt server:models/   # no adapting: hold 16 Mbit/s
netload send --crowded yield model.pt server:models/  # step aside for a competing upload
netload send --no-resume model.pt server:models/      # send it all, whatever the receiver holds
netload send --retry-for 1h model.pt server:models/   # keep reconnecting for up to an hour
netload send --overwrite model.pt server:models/      # replace the file if it is already there
netload send --cc bbr model.pt server:models/         # ask this machine's kernel for BBR on the upload

netload config                        # every setting and where it comes from
netload config set budget 20ms        # keep a setting, instead of typing the flag each time
```

How the two ends meet:

- `netload send file host:path` runs your own `ssh`, exactly as scp would, so everything SSH already does for you still applies: keys, an agent, a password prompt, aliases and jump hosts in `~/.ssh/config`. Through it netload starts a receiver on the host for this one file. The receiver answers with one line, carried back by SSH: the port it opened and a secret made for this upload alone.
- The upload then goes straight from sender to receiver, not through SSH. That is what lets netload pace it, measure it, and reconnect when the network changes, and it is why the upload survives the SSH session ending.
- Everything is encrypted (TLS 1.3), and before a word about the file is exchanged each end proves to the other that it holds the secret, in a way tied to that one encrypted connection. The secret itself never crosses the network. Someone who intercepts the connection cannot read it, cannot alter it, and cannot pose as either end.
- The host must have netload installed, and **one port from 7420 to 7439 must be open between the two machines: TCP for the data and UDP for the latency probes.** The receiver takes the first free one; `--port` names one. It listens only on the address your SSH connection arrived at. If UDP is blocked the upload still works, steering by the data connection's own round trip, and the summary says so.
- The path reads as it does for scp: relative to your home directory on the host; end it with `/` (or leave it empty) to keep the file's name. It is fixed when the receiver starts, so nothing sent over the network can point it at another file.
- The receiver exits when the file has arrived, been verified, and the sender has said it heard; or when the sender says it has given up (an interrupt, a failure); or, if it hears nothing, after as long as the sender would keep retrying. A receiver nobody can reach exits after a minute.
- If netload is not where SSH commands on the host look for programs, `--remote-path /path/to/netload` says where it is. `--ssh "ssh -p 2222"` changes the ssh command.
- Not yet: a host that can only be reached through a jump host (SSH gets there; the upload's own connection cannot), and copying netload to the host for you.

A receiver that stays up, for machines without SSH between them or for many uploads:

```bash
netload config token new              # on one machine: makes a long random token, readable only by you
                                      # then copy that file to the other machine (the command says how)

netload recv --dir /srv/incoming                        # on the receiving machine
netload send --direct model.pt server:models/           # on the sending machine
```

- With `--direct` the token takes the place of the one-time secret: same encryption, same proof. The receiver refuses to start with a token shorter than 16 characters.
- The destination path is then relative to the receiver's `--dir`. The receiver refuses absolute paths, `..`, and symbolic links, so a sender can never write outside that directory.

Both ways:

- The file is written as `name.netload-partial` and renamed only after its SHA-256 matches the sender's. An existing file is refused unless `--overwrite` is given (to `send` over SSH, to `recv` otherwise).
- An interrupted upload leaves its partial file on the receiver, and the next upload to the same name continues it. The receiver offers what it holds (a length and a SHA-256); the sender checks that against its own file and either continues from there or, if the file has changed, sends it all again. Checking costs each side one read of those bytes. `--no-resume` skips it and starts afresh.
- A lost connection is replaced: netload tries again after 0.5 s, 1 s, 2 s and then every 3 s, and continues from the receiver's copy. It gives up after 10 minutes without that copy growing (`--retry-for`; `0` never retries). A connection counts as lost when nothing has been acknowledged for 30 s, and sooner when netload can see that the path is back: if the connection has been stuck for 2 s and the echo probes are being answered again, it is replaced at once instead of waiting for TCP's own timer. On the test bench an upload is sending again 0.3 s after a 10 s or 16 s silence ends, and back to speed in under 5 s. Each new connection starts its rate from scratch, because a connection is usually lost when the path changes. A refusal (wrong token, a name that is not allowed, a file that already exists) and a first connection that cannot be made are not retried.
- Two receivers never write one file at once, even two processes on the same machine: whichever is writing holds a lock on the partial file.
- On a terminal netload shows the dashboard above, on standard error; when its output goes to a file or a pipe it shows nothing until the end, as before. `--progress dash|plain|none|auto` chooses (`plain` prints a line every 5 s).
- Settings you would otherwise type every time live in a file: `netload config set budget 20ms`. The settings are `budget`, `crowded`, `rate`, `port`, `progress`, `retry-for`, `cc`, `ssh` and `remote-path`. A flag on the command line beats the environment (`NETLOAD_BUDGET` and so on), which beats the file. `netload config` shows every value and where it came from; `netload config path` says where the file is.
- For `--direct` and `recv`, the token comes from `--token`, else `NETLOAD_TOKEN`, else a token file kept next to the settings, which `netload config token new` (a random one) or `netload config token set` (one you type) writes. netload refuses a token file that other users can read, and never prints the token.
- The rate starts at 1 Mbit/s and doubles every second until the delay first passes two thirds of the budget. Each time that happens the rate is cut, by 5% to 15% depending on how much queue there is, and netload remembers the rate at which the delay appeared (the limit). It waits for the queue to drain, returns to the limit within 0.5 to 3 s, and then tests it: 1% past the limit, then 2%, 4% and 8%, about half a second each for as long as the delay stays calm. Calm at 8% means the link got faster, and the rate goes back to doubling. It never goes below 100 kbit/s.
- If a cut turns out to be far too small (the link itself got slower: delay over 30 ms and less than 85% of the allowed rate getting through), netload cuts again after 0.2 s instead of waiting the usual half second.
- Packet loss slows netload down only when delay comes with it, or when it is heavy (over 3% of packets). Random loss on a path with no queue is left to TCP underneath.
- Two netload transfers on one link share it. A transfer whose push past its limit mostly gets through holds less than half the link, so it pushes further next time; the smaller transfer gains on the larger until they are about even. A transfer that starts on a link another netload already fills keeps ramping through that transfer's sawtooth instead of stopping at its first sign.
- When another upload fills the link, slowing down does not lower the delay. By default (`--crowded hold`) netload stops cutting and keeps a share of the link, about 45% next to an unthrottled upload on the test bench, and is back to speed within about 2 s of the other upload stopping. Other traffic waits the same either way, because the competitor fills the queue. `--crowded yield` keeps slowing down instead, to the floor.
- When the path itself gets longer (a route change, moving to another network), the extra round trip looks like delay that no amount of slowing down removes. netload recognises that by the delay sitting perfectly still for 3 s despite four cuts, measures the path afresh, and carries on. The end-of-run summary counts how often that happened.
- On a path whose round trip jitters by more than about 25 ms (some Wi-Fi), netload cannot tell jitter from a queue and runs slow. The end-of-run summary says so when it happens.
- `--rate` takes `kbit`, `mbit` or `gbit` (decimal). It is a ceiling when adapting and the exact rate with `--fixed`. `--fixed` without `--rate` sends with no limit at all.
- `--pacing user|kernel|both` chooses how the rate is held. The default is `user` (netload spaces its own writes); on the test bench the three were indistinguishable, see "M2 results" in [PLAN.md](PLAN.md).
- A standing receiver's default port is 7420 (`--port` on `send --direct`, `--listen` on `recv`).
- `--cc` asks the sending machine's kernel for a congestion control algorithm on the upload's connection. Only the sending side matters. The kernel must have it and allow it (`net.ipv4.tcp_allowed_congestion_control`); netload checks before starting anything.
- While sending, netload measures how much delay the upload adds, two ways: with small UDP echo packets (50 a second, about 37 kbit/s) that show what another flow experiences, and from the data connection's own round-trip time. The echo packets steer the rate; the data connection stands in when they are unavailable. The result is printed when the transfer ends, and `--telemetry FILE` records every sample and every rate decision as JSON lines.
- The receiver answers those echo packets on the UDP port with the same number as its data port. Every probe and every reply is signed with a key that the two ends derive from their encrypted connection, so the receiver answers only its own transfer's sender, each probe once, never with more bytes than it received, and under a rate limit; and the sender believes only replies from its receiver. Nothing unsigned is ever answered. `--no-probes` on either side turns them off (on the receiver, no UDP port is opened).

## Architecture

```mermaid
flowchart TD
    A["Go CLI and Daemon"] --> B["Transfer Manager"]
    B --> C["C++ Rate Controller"]
    C --> D["Token Bucket and Pacing"]
    D --> E["Encrypted TCP Connections"]
    E --> F["Remote Go Receiver"]
    A --> K["SSH: start the receiver, fetch a one-time secret"]
    K --> F

    E --> G["Network Measurements"]
    G --> H["RTT and Congestion Estimator"]
    H --> C

    G --> I["Live Terminal Dashboard"]
    B --> J["Reconnect and Resume"]
    J --> E
```

## How it works

Suppose your unloaded network latency is 18 ms.

A large upload starts and your measured latency increases to 120 ms.

netload detects the increase and reduces the upload rate until latency approaches its configured budget.

$$
\text{Estimated added delay} = RTT_{\text{current}} - RTT_{\text{baseline}}
$$

The controller (`core/rate_controller.cpp`) is, at its heart:

```cpp
if (added_delay > latency_budget * 2 / 3) {
    limit     = delivered_rate;               // remember where the delay appeared
    gap       = limit * cut;                  // cut: 5% to 15%, sized to the queue
    send_rate = limit - gap;                  // then wait for the queue to drain
} else if (t < K) {                           // t: seconds since the queue drained
    double x  = 1.0 - t / K;                  // K = cbrt(gap / 0.2 Mbit/s): 0.5 to 3 s
    send_rate = limit - gap * x * x * x;      // back to the limit, flattening as it arrives
} else {
    send_rate = limit * (1.0 + 0.01 * (1 << step));   // test it: 1, 2, 4, 8% past
    // calm for half a second: step++. Calm at 8%: the link got faster, double again.
}
```

Around that sit the rules for the cases a threshold alone gets wrong: a competing upload, a second netload transfer, a path that changed length, measurements that stop arriving, random packet loss, and loss on a link whose queue is too short for delay to show.

## Technical skills

| C++ | Go | Linux |
|---|---|---|
| Token buckets | Concurrent connections | TCP_INFO |
| Packet pacing | Transfer management | Socket programming |
| Memory management | Network services | epoll |
| Lock-free queues | Resumable transfers | Traffic control |
| Control algorithms | CLI and configuration | Network namespaces |
| Latency histograms | Streaming telemetry | cgroups |

## Has this been done before?

Yes, the underlying ideas are relatively mature.

CAKE-autorate dynamically adjusts network bandwidth based on latency measurements, while [Trickle](https://manpages.ubuntu.com/manpages/tenacious/man1/trickle.1.html) provides application-level bandwidth shaping as a lightweight userspace shaper.

netload's differentiation is a laptop-oriented, application-level transfer manager that works across changing networks and learns transfer profiles without requiring router configuration.

The biggest limitation is that netload can directly control only the traffic it manages. Congestion caused by other devices or an unrelated network bottleneck can still affect responsiveness.

**Difficulty:** 7/10
**Estimated development:** 4–6 weeks
**Primary languages:** Go and C++
