# netload build plan

Scope: the core project only — a built-in uploader that keeps added latency within a budget. No LLM features, no wrapping of other programs, no daemon until the core loop is proven.

## What "done" means for the core

On an emulated 20 Mbit/s uplink with 20 ms base RTT and a 15 ms budget:

| | Unthrottled upload | netload target |
|---|---|---|
| Added latency seen by another flow (p95) | hundreds of ms | ≤ 30 ms (2× budget) |
| Goodput | ~100% of link | ≥ 80% of link |

These are starting targets; M1 measures the real unthrottled numbers and M4 is judged against them. Every later change is evaluated on the same two axes: latency added to *other* traffic, and throughput kept.

## Design decisions

1. **Linux is the target, developed in WSL2 (Ubuntu 24.04).** The sender depends on `TCP_INFO`, and the test bench needs network namespaces and `tc`. The WSL2 kernel here (6.6.87) has netem, tbf, htb, fq and fq_codel available and veth/netns built in.
2. **Go owns I/O; C++ is a pure library.** The C++ core has no sockets, no threads and no clock — time and measurements are passed in, a rate and pacing decisions come out, through a small C ABI called from Go via cgo. This makes the controller deterministic, so it can be unit-tested and replayed against recorded traces without a network. A C++ epoll data plane stays a stretch goal, only if the Go path proves to be the limit.
3. **Two latency signals.** Small echo probes measure what *another* flow experiences, and they drive the controller. `TCP_INFO` on the data connection is the fallback when probes are switched off or blocked, with one packet gap subtracted. (Originally the other way round; reversed in M4 because M3 showed the TCP signal reads high by one packet gap, which grows as the rate falls and would make a slowing sender slow further.)
4. **Build the test bench before the controller.** A controller can't be tuned without a repeatable way to see the problem.
5. **One process, one transfer in v1.** `netload send` talks directly to `netload recv`. The daemon (several transfers sharing one budget) comes after the single-transfer loop works.
6. **Lab-only transport first, then none of it.** Up to M6 the transport was plain TCP with a pre-shared token, for the namespace bench and trusted networks only. M7 replaced it outright: every connection is TLS 1.3 with both ends proving a shared secret, the receiver is started over SSH, and there is no unencrypted mode left, on the bench or anywhere else.

## Architecture

```mermaid
flowchart TD
    subgraph Laptop["Laptop: netload send (one process)"]
        CLI["CLI (Go)"] --> TM["Transfer manager (Go)"]
        TM --> DASH["Live dashboard (Go)"]
        TM --> SND["TCP sender (Go): paced writes, TCP_INFO samples"]
        SND <-->|"samples in, rate out (cgo)"| CORE["Rate core (C++): estimator, controller, token bucket"]
        TM --> PRB["Echo prober (Go)"]
        PRB --> CORE
    end
    SND --> LINK["Bottleneck uplink"]
    PRB --> LINK
    LINK --> RCV["netload recv (Go): writes file, verifies, answers probes"]
```

### Control loop (every tick, 20 ms)

1. **Measure** — Go reads `TCP_INFO` (RTT, bytes sent and acknowledged, retransmits) and probe RTTs.
2. **Estimate** — core keeps a baseline (windowed minimum RTT) and a filtered current RTT; added delay = current − baseline.
3. **Decide** — core compares added delay with a threshold (two thirds of the budget) and updates the send rate: a cut of 5% to 15%, sized to the queue, when over it; otherwise it waits for the queue to drain, returns to the rate it remembers the delay appearing at, and tests past that rate in doubling steps. It also notices when cuts stop helping, and either tells Go to measure the path afresh (the delay sits still: the path changed) or stops cutting and holds its rate (the delay moves: someone else is filling the link; `--crowded yield` keeps cutting instead).
4. **Pace** — Go applies that rate to the token bucket, which it asks before each chunk write, sleeping when told to.

### C ABI sketch

```c
nl_core* nl_core_new(const nl_config* cfg);              // budget, min/max rate, gains
void     nl_core_on_sample(nl_core*, uint64_t now_ns, const nl_sample* s);
void     nl_core_tick(nl_core*, uint64_t now_ns);        // run estimator + controller
uint64_t nl_core_acquire(nl_core*, uint64_t now_ns, uint64_t want_bytes,
                         uint64_t* wait_ns);             // token bucket
void     nl_core_snapshot(const nl_core*, nl_stats* out);// for dashboard and logs
void     nl_core_free(nl_core*);
```

Built so far (ABI version 6, `core/netload_core.h`), as three separate pieces that Go joins, rather than the single `nl_core` sketched above. Keeping them apart lets each be tested alone, and lets the controller be driven against a simulated link with no bucket at all:

- the token bucket: `nl_bucket_new` / `nl_bucket_take` / `nl_bucket_set_rate` / `nl_bucket_free`. `take` returns bytes granted in whole packets, or a wait time.
- the delay estimator: `nl_delay_new` / `nl_delay_on_sample` / `nl_delay_get` / `nl_delay_free`. It takes round-trip samples and returns the baseline, the current delay and their difference (added delay), each a windowed minimum.
- the rate controller: `nl_control_new` / `nl_control_tick` / `nl_control_rate` / `nl_control_free`. Each tick it is given the added delay (if known), the rates sent and acknowledged, and whether packets are being lost; it returns the rate to send at. The bucket gained `nl_bucket_set_depth` so its depth can follow the rate. Since version 5 the controller is also given the path's base round trip, can be told to hold rather than yield when crowded, and can return a "rebase" event; the estimator gained `nl_delay_rebase`, which Go calls when it sees that event. Version 6 makes holding the default (the flag asks for yielding) and gives the controller the time one packet takes at the current rate.

### Repository layout

```
cmd/netload/          Go entry point: send (and how it starts a receiver over SSH), recv (standing and one-shot), config
internal/wire/        wire protocol: frames and control messages
internal/secure/      encryption (TLS 1.3) and the two-way proof of a shared secret
internal/transfer/    sender (paced writer, reconnect and resume), receiver (path safety, checksums, partial files)
internal/tcpinfo/     TCP_INFO sampler (Linux)
internal/probe/       UDP echo prober and responder, every packet signed
internal/telemetry/   measurement log (JSON lines)
internal/tui/         live dashboard and the plain progress lines
internal/config/      settings file and token file
internal/console/     what netload asks of the terminal (is it one, how wide)
core/                 C++17 rate core (*.cpp, netload_core.h) plus its Go binding (core.go)
core/tests/           native C++ tests, built with CMake
bench/netbench/       the test bench (Python): topology, runner, analysis, plots
```

The C++ sources and the Go binding share `core/` on purpose: cgo compiles the `*.cpp` files in a package's own directory, so `go build` and `go test` work with no separate library step and Go's build cache notices C++ changes. CMake builds the same files natively for the C++ tests.

### Test bench

```mermaid
flowchart LR
    C["client namespace: netload send + latency probe"] --- R["router namespace: 20 Mbit/s limit, deep queue, 10 ms delay each way"]
    R --- S["server namespace: netload recv"]
```

Three network namespaces joined by veth pairs. The router's egress is rate-limited with a deep queue so an unthrottled upload produces the latency spike netload exists to prevent. A scenario runner changes conditions mid-transfer and records goodput and probe latency.

## Milestones

Each milestone ends with something runnable and a check that proves it works.

| # | Milestone | What gets built | Done when | Rough size |
|---|---|---|---|---|
| M0 | Skeleton — **done** | Git repo, Go module, CMake core, one `make` that builds both, toolchain installed in WSL | `make test` runs one Go test and one C++ test | half a day |
| M1 | Test bench — **done** | Namespace scripts, latency probe, scenario runner, plot script | One command reproduces the problem: unthrottled upload, probe latency before/during, as numbers and a plot | 2–3 days |
| M2 | Plain transfer — **done** | `netload send` / `recv`, framed protocol, checksum, fixed `--rate` cap using the C++ token bucket through cgo | File arrives byte-identical; measured rate within 5% of the cap | 3–4 days |
| M3 | Measurement — **done** | `TCP_INFO` sampler, echo probes, baseline and added-delay estimator, JSONL telemetry | Estimated added delay tracks probe-measured delay on the bench (plot of both) | 3–4 days |
| M4 | Control loop v1 — **done** | Threshold controller in C++ (cut to 85% over the threshold, climb 3% a second under it, doubling at startup), steering from probes with TCP as fallback, adaptive by default in the CLI | Meets the targets above on the steady-state scenario | ~1 week |
| M5 | Controller v2 — **done** | Climb that returns to a remembered limit and restarts doubling after a quiet spell, yield or hold against competing traffic (`--crowded`), baseline re-measurement after a path change, 50 probes a second against jitter; model-link and trace-replay tests in C++; bench scenarios that change the link mid-transfer | Holds the targets across all scenarios below | ~1 week |
| M5.1 | Random loss, sharing, recovery — **done** | Loss that counts only with delay, cuts sized to the queue, a limit that is tested rather than waited out, two transfers that share a link, hold as the default | Six new targets and every M5 target, three clean runs each | 1 day |
| M6 | Usability — **done** | Resume proved by hash, automatic reconnect, live dashboard, `netload config`, token file | Interrupt a transfer, resume it, watch it on the dashboard | 1 day |
| M7 | Real networks | SSH bootstrap, encrypted data connection, runs over real Wi-Fi to a real server | Upload to a remote machine while a video call stays smooth; numbers recorded | 3–4 days |

Scenarios for M4–M5: steady link; capacity drops by half mid-transfer; competing bulk flow starts and stops; base RTT shifts (simulated network change); jittery link (simulated Wi-Fi); shallow queue (loss before delay).

### M1 baselines (measured 2026-12-16)

20 Mbit/s link, 20 ms base round trip, 200 ms drop-tail queue; 60 s upload. Details in [bench/README.md](bench/README.md).

| Scenario | Goodput (% of capacity) | Added latency p50 | p95 | p99 |
|---|---|---|---|---|
| Unthrottled upload (TCP CUBIC) | 100% | 168.2 ms | 199.2 ms | 209.3 ms |
| Paced cap at 95% | 95% | 0.0 ms | 0.4 ms | 2.6 ms |
| Paced cap at 80% | 80% | 0.0 ms | 0.2 ms | 0.6 ms |
| Paced cap at 50% | 50% | 0.0 ms | 0.2 ms | 0.8 ms |
| Bursty cap at 80% (128 KB writes) | 80% | 10.4 ms | 41.1 ms | 43.8 ms |

What this tells the later milestones:

- **The target is reachable.** A sender that knows the link speed and paces smoothly gets 95% of capacity for under 1 ms of added latency. netload's job is to find that rate without being told it, so the M4 target (≥ 80% of capacity at ≤ 30 ms p95) has plenty of room.
- **Pacing granularity matters as much as the rate.** The same 80% average rate costs 41 ms p95 when sent as 128 KB bursts and 0.2 ms when sent a packet at a time. M2's chunk size and pacing interval decide this.
- **Maximum latency is noisy on this VM** (isolated 20–45 ms spikes with an empty queue, even when idle). Judge by p95 and p99.

### M2 results (measured 2026-12-17)

Same link as M1. netload sent a random file sized to last 60 s at a fixed `--rate`, three runs per pacing mode, next to three runs of the iperf3 paced baseline in the same session. Values are the median of three runs, with the range in brackets. One further run was discarded by the bench's own health check (the VM was being stalled: probe timers 2.1 ms late on average against 0.3–0.65 ms otherwise) and repeated.

| Scenario | Rate (% of cap) | Added latency p95 | p99 |
|---|---|---|---|
| iperf3 paced cap, 80% | 100.0% | 1.1 ms (0.4 to 2.5) | 5.6 ms (2.0 to 7.9) |
| netload 80%, user pacing | 99.6% | 1.4 ms (1.3 to 1.5) | 3.1 ms (2.9 to 3.1) |
| netload 80%, kernel pacing | 99.6% | 1.7 ms (0.8 to 2.5) | 3.3 ms (2.1 to 4.7) |
| netload 80%, both | 99.7% | 1.7 ms (0.8 to 2.0) | 3.3 ms (2.2 to 5.4) |
| iperf3 paced cap, 95% | 100.0% | 0.5 ms (0.4 to 1.8) | 3.0 ms (2.2 to 3.8) |
| netload 95%, user pacing | 99.7% | 1.4 ms (0.1 to 1.4) | 3.2 ms (0.7 to 3.3) |
| netload 95%, kernel pacing | 99.5% | 1.1 ms (1.0 to 2.1) | 2.8 ms (2.3 to 5.7) |
| netload 95%, both | 99.7% | 1.3 ms (1.0 to 1.9) | 3.3 ms (2.7 to 4.1) |

Against the done criteria:

- **Byte-identical:** all 18 clean netload runs, checked by the bench independently of netload's own SHA-256 check.
- **Rate within 5% of the cap:** 97.0% to 99.9% in every clean run; medians 99.5% to 99.7%. The shortfall is the bucket never running ahead of its rate.
- **p95 added latency at 80% within 2 ms of the paced baseline:** 1.4 ms against 1.1 ms measured the same day (0.2 ms on 2026-12-16).

What this tells the later milestones:

- **The three pacing modes cannot be told apart here.** Their ranges overlap at both caps, and they overlap the iperf3 baseline. With a 5 ms bucket depth, a late wake-up sends at most six or seven packets at once (about 4 ms of queue at 20 Mbit/s), and the kernel has little left to smooth. The default is therefore `user`: no kernel dependency, and only one rate for the M4 controller to change. `kernel` and `both` stay as `--pacing` options.
- **This VM's noise floor is about 1 to 2 ms at p95.** The same iperf3 baseline measured 0.2 ms yesterday and 0.4 to 2.5 ms today. Differences smaller than that need repeated runs (`netbench compare`), and M4's target (30 ms p95) is far above it.
- **A stalled sender falls short rather than bursting.** In the discarded run the VM was paused often enough that user pacing delivered 83% of its cap; tokens beyond the bucket depth are dropped, not saved up. That is the safe direction for a tool whose job is protecting latency, and the M4 controller should treat "rate achieved" and "rate allowed" as different numbers.
- **Very low rates or very large packets need a deeper bucket.** If the bucket holds only one packet, every late wake-up loses tokens. The pacer keeps room for two packets (found on loopback, where a packet is 64 KB).

### M3 results (measured 2026-12-17)

Same link as M1. During a 60 s upload netload estimated the delay it was adding in two ways (from the TCP connection's own round-trip time, and from its UDP echo probes), and the bench compared each estimate, in 100 ms steps, with what the independent probe flow measured. Three clean runs per scenario; values are the median, with the range in brackets. Three further runs were discarded by the bench's health checks (the VM was being stalled) and repeated.

| Scenario | Signal | True added delay p50 / p95 | Median error | Error p95 | Lag | Detection delay |
|---|---|---|---|---|---|---|
| Unlimited (queue 140 to 200 ms) | TCP | 167 / 198 ms | 2.8 ms (2.6 to 2.8) | 13.9 ms (13.7 to 14.5) | 220 ms | 137 ms (121 to 140) |
| | Probes | | 4.0 ms (3.7 to 4.2) | 17.1 ms (17.1 to 18.0) | 240 ms | 198 ms (181 to 199) |
| Cap at 102% (queue fills slowly) | TCP | 167 / 198 ms | 2.8 ms (2.6 to 3.2) | 8.4 ms (7.5 to 10.8) | 220 ms (200 to 220) | 118 ms (100 to 121) |
| | Probes | | 3.8 ms (3.7 to 4.3) | 12.3 ms (11.8 to 14.9) | 240 ms | 162 ms (140 to 219) |
| Cap at 50% + 20 s competing upload | TCP | 0 / 190 ms | 1.3 ms (1.1 to 1.3) | 11.9 ms (10.8 to 15.8) | 200 ms (180 to 200) | 159 ms (158 to 159) |
| | Probes | | 0.2 ms (0.1 to 0.3) | 14.8 ms (14.3 to 15.2) | 220 ms (200 to 220) | 218 ms (198 to 219) |
| Cap at 80%, no queue (control) | TCP | 0 / 0.1 ms | 0.7 ms (0.6 to 0.8) | 0.9 ms (0.7 to 1.1) | n/a | n/a |
| | Probes | | 0.1 ms (0.1 to 0.2) | 0.3 ms (0.2 to 0.9) | n/a | n/a |
| Cap at 5%, no queue (control) | TCP | 0 / 0.2 ms | 12.1 ms (12.0 to 12.1) | 12.4 ms | n/a | n/a |
| | Probes | | 0.1 ms (0.1 to 0.2) | 0.3 ms (0.2 to 0.3) | n/a | n/a |

"Lag" is how far the estimate must be shifted in time to fit the truth best. "Detection delay" is the time from the true added delay crossing 15 ms (the latency budget) to the estimate crossing it. Charts: `tracking.png` in each run folder and in the pooled report under `bench/results/`.

Against the pass marks set before measuring:

- **Median error ≤ 5 ms: met** by both signals in every queue-forming scenario (0.2 to 4.0 ms).
- **Error p95 ≤ 25 ms: met** by both (8.4 to 17.1 ms). The large errors are brief, at the moments the queue collapses or jumps.
- **Estimate p95 ≤ 3 ms with no queue: met at 80% by both; missed at 5% by the TCP signal** (12 ms), met there by the probes.
- **Lag ≤ 200 ms: missed** by 0 to 40 ms. The mark was wrong rather than the estimator: see below.

What this tells the later milestones:

- **Both signals are accurate enough to control from.** A 30 ms p95 target needs the estimate to be right to a few ms near 15 ms of added delay; both are.
- **Lag cannot be less than the round trip itself.** A packet that waits 180 ms in the queue reports that 200 ms after it was sent (20 ms path + 180 ms queue), so with a 200 ms queue a lag of 200 ms or more is physics. The lag shrinks with the queue: what matters is how soon the estimate crosses the budget while the queue is still shallow, which is the detection-delay column.
- **Detection delay is 120 to 160 ms for TCP and 160 to 220 ms for probes, and almost all of it is the filter window** (the minimum over the last 100 ms for TCP, 200 ms for probes; M3 decision 5). M4 should treat the window as a tuning knob: shorter reacts sooner but lets single noisy samples through.
- **The TCP signal reads high by exactly one packet gap.** Measured offset against the gap between paced packets: 0.74 ms against 0.77 ms at 80%, 1.14 against 1.23 at 50%, 12.05 against 12.12 at 5%, and 31.8 against 32.8 on loopback (64 KB packets at 8 Mbit/s). This is what delayed acknowledgements would produce: the receiver acknowledges every second packet, so the first of each pair waits one gap, and the kernel's round-trip time includes that wait. The connection's baseline is set during the handshake, before pacing starts, so the gap shows up as added delay. At rates near the link speed it is under 1 ms and harmless; at low rates it is larger than the budget. M4 must either subtract the gap (the sender knows its own rate and packet size) or rely on the probes below some packet rate. The probes do not have this problem.
- **The probes are the cleaner signal and the TCP signal is the faster one** (20 ms samples against 50 ms, and a shorter window). M4 can use both.
- **The bench now discards runs stalled for only a few seconds.** A run can be clean on average and still have a 5 s stall that shows as 7 ms of "true" added latency with an empty queue. The new check looks at each 5 s stretch on its own.

### M4 results (measured 2026-12-17)

`make bench-adapt`: netload choosing its own rate against a 15 ms budget, judged by the independent probe flow. Medians, with the range across clean runs in brackets. Report: `bench/results/20261217-194226-compare`.

| Scenario | Clean runs | Goodput (% of link) | Added delay p95 | p99 | Worst delay in startup | Cuts per minute |
|---|---|---|---|---|---|---|
| 20 Mbit/s link (the gate) | 4 | 87.7% (84.7 to 88.1) | 7.8 ms (7.5 to 8.5) | 16.8 ms | 33.5 ms (29.6 to 35.7) | 8 |
| 5 Mbit/s link | 2 | 88.1% | 8.5 ms (7.6 to 9.5) | 20.0 ms | 53.1 ms (46.2 to 60.0) | 7 |
| 50 Mbit/s link | 1 | 85.0% | 8.4 ms | 18.3 ms | 32.9 ms | 7 |
| 20 Mbit/s plus a 20 s competing upload | 1 | 18.1% | 194 ms (the competitor's own queue) | 199 ms | 40.6 ms | 13 |

Against the targets (goodput ≥ 80% of the link, added delay p95 ≤ 30 ms, over the whole transfer including startup):

- **Met on the steady link in all four clean runs**, and on the 5 and 50 Mbit/s links with the same settings. For comparison, an unthrottled upload on this link adds about 190 ms at p95 (M1).
- **Not met with a competing upload**, which was reported for information and is M5's subject.

Three further 20 Mbit/s runs were set aside by the bench's health checks. Two still met both targets (84.5% and 87.5%). The third reached only 70% and is the most useful run of the day; see the second lesson.

What the bench taught, for M5:

- **The fluid-model simulation was a fair guide.** It predicted 89% goodput, 9.0 ms p95 and a 46 ms startup spike; the bench gave 88%, 7.8 ms and 34 ms. The C++ tests keep that simulated link (0.5 to 1000 Mbit/s, capacity drops and rises).
- **A cut that lands far below the link's speed takes far too long to recover from.** Climbing 3% a second doubles the rate every 23 s. In the 70% run the machine froze netload's receiver for half a second during the opening ramp; netload read that as delay, ended the ramp at 8 Mbit/s, and needed 40 s to climb back to 19. The competing-upload run shows the same thing at full size: pushed to the 100 kbit/s floor, netload would need about three minutes to return. M5 needs a faster way back up when delay stays low and the rate is far below what recently worked.
- **Against a competing loss-based upload netload gives way completely.** The competitor fills the queue whatever netload does, so the delay never falls under the threshold and netload cuts to its floor within 4 s. That is the known behaviour of a delay-based sender next to a loss-based one. It protects nobody (the delay is the competitor's) and costs netload its whole rate. M5 must decide what netload should do when slowing down does not reduce the delay.
- **The opening ramp overshoots once, by design:** 30 to 36 ms for about 0.3 s at 20 and 50 Mbit/s, 46 to 60 ms at 5 Mbit/s, where each packet is a larger share of the queue. It is inside the p95 target and outside the budget.
- **After startup the delay is a sawtooth:** under 3 ms most of the time, a spike of 15 to 25 ms about every 7 s as the climb finds the link's limit. Other traffic sees p95 of 8 ms and p99 of 17 ms. A gentler approach to the limit (M5's proportional update) would trade some of those spikes away.
- **Loss never triggered a cut on a clean link** (0 or 1 retransmits per run): the delay threshold always fires first with a 200 ms queue. The loss rule is untested on the bench until a short-queue scenario exists.
- **The bench now detects a frozen netload process.** If one of netload's own probes takes over 100 ms longer than anything the independent probe saw at the same time, the delay was in the machine, not on the link, and the run is set aside. Clean runs read under 20 ms on this check; the two flagged runs read 271 and 431 ms.

### M5 results (measured 2026-12-18)

`make bench-adapt`: the M5 controller against a 15 ms budget, judged by the independent probe flow. Medians, with the range across clean runs in brackets. Three clean runs of every scenario. Report: `bench/results/20261218-193851-compare`.

| Scenario | Goodput (% of link) | Added delay p95 | Back at 80% of the link after | Targets | Met |
|---|---|---|---|---|---|
| 20 Mbit/s link | 92.1% (88.7 to 92.2) | 8.4 ms (8.1 to 9.8) | n/a | goodput ≥ 80%, p95 ≤ 30 ms | 3 of 3 |
| 5 Mbit/s link | 93.1% (92.1 to 93.3) | 8.9 ms (7.8 to 9.4) | n/a | the same | 3 of 3 |
| 50 Mbit/s link | 90.3% (90.0 to 90.3) | 7.7 ms (7.6 to 9.0) | n/a | the same | 3 of 3 |
| Link at half speed for 20 s | 85.4% (85.3 to 87.9) | 8.4 ms (7.9 to 8.5) | 8.5 s (3.1 to 9.2) | back within 10 s, p95 ≤ 30 ms | 3 of 3 |
| Competing upload for 20 s (yield, the default) | 51.8% (48.1 to 55.4) | 7.7 ms outside it | 14.2 s (9.3 to 16.6) | back within 20 s | 3 of 3 |
| Competing upload, `--crowded hold` | 70.2% (63.7 to 70.9) | 8.8 ms outside it | 1.8 s (0.6 to 11.6) | none | for information |
| Path gets 30 ms longer | 88.2% (87.9 to 88.8) | 8.5 ms (8.5 to 9.2) | 4.8 s (4.7 to 4.8) | back within 10 s, goodput ≥ 80% | 3 of 3 |
| Jitter, 10 ms spread | 89.8% (89.1 to 91.6) | 7.5 ms (4.9 to 7.9) | n/a | goodput ≥ 80%, p95 ≤ 30 ms | 3 of 3 |
| Jitter, 20 ms spread | 88.3% (86.2 to 89.2) | 8.6 ms (8.3 to 9.8) | n/a | none | for information |
| Queue only 5 ms deep | 87.3% (74.6 to 88.9) | 4.2 ms (3.0 to 4.2) | n/a | none | for information |

While the competing upload ran (delay here is the competitor's queue):

| | netload's share of the link | Delay other traffic saw, median |
|---|---|---|
| yield | 5.5% (4.7 to 8.1) | 159 ms (115 to 180) |
| `--crowded hold` | 36.5% (34.5 to 37.8) | 157 ms (119 to 170) |

**Every target set for M5 was met in three clean runs.** Against M4 on the steady link, goodput went from 87.7% to 92.1% for the same delay (p95 7.8 ms then, 8.4 ms now). Three runs of the first round (the 20, 5 and 50 Mbit/s links) were set aside by the bench's health checks while other programs loaded the machine; the 50 Mbit/s one had reached only 80.3%. They were repeated on a quiet machine.

What was built:

- **Climb.** After a cut netload remembers the rate at which the delay appeared, returns to it within 5 s along a cubic curve, lingers under it, then probes above. Ten seconds without a cut and with little delay, it doubles again. A second cut for the same queue does not lower the remembered rate.
- **Crowded link.** Four cuts in a row that do not lower the delay mean the delay is not netload's. If the delay is also still (within 4 ms for 3 s) the path changed, see below. Otherwise someone else is filling the link: netload keeps cutting (yield) or, with `--crowded hold`, stops cutting and keeps its rate until the delay clears.
- **Path change.** The controller returns a "rebase" event; Go clears both estimators' baselines and the controller starts its ramp again.
- **Jitter.** 50 echo probes a second instead of 20, so each 200 ms measuring window holds ten. The end-of-run summary reports the mean difference between neighbouring probes and says the path is noisy above 7 ms (0.7 of the cut threshold).
- **Tests.** The model link in `core/tests/rate_controller_test.cpp` gained a competing sender, capacity that returns, a path that changes length and jitter. `core/tests/replay_test.cpp` replays 40 s of a recorded bench run (the route change) and requires the same decision at each of its 1,999 ticks.
- **Telemetry format 3** records the controller's inputs exactly (nanoseconds), which is what makes replay possible.

What the bench taught, for later:

- **The simulation was right about rates and wrong about a competitor's delay.** Predicted and measured: steady goodput 92.8% and 92.1%; share while yielding 6% and 5.5%; route change recovery about 4 s and 4.8 s. But it predicted that holding would cost other traffic about 50 ms more delay than yielding (132 ms against 88 ms). Measured, there is no difference (157 ms against 159 ms): a real CUBIC upload fills the 200 ms queue to the brim whatever netload does. On this evidence holding gets six times the share for no extra delay, and the default (yield) deserves a second look with more kinds of competitor.
- **A competitor's queue can look like a path change.** CUBIC holds the queue almost flat for seconds at a time. In 2 of 3 yield runs and 1 of 3 hold runs netload took that for a longer path and measured its baseline afresh. It added no delay (netload was at its floor) but forgot its remembered rate, and returned in 14 to 17 s instead of 9 s. Delay alone cannot tell the two cases apart.
- **Recovery after the link speeds up depends on when the last cut was.** netload doubles again 10 s after its last cut, so the three runs took 3.1, 8.5 and 9.2 s. A cut just before the link speeds up would take about 11 s, over the 10 s limit. The target was met three times but not by a safe margin.
- **Restarting the ramp after a path change overshoots:** one spike of 65 to 79 ms for about half a second. Keeping the remembered rate across a re-measurement, rather than doubling from scratch, would avoid it.
- **The opening ramp's spike, as measured** (reported, not changed, by decision): 37 to 40 ms at 20 and 50 Mbit/s, 61 to 69 ms at 5 Mbit/s, 41 to 56 ms with jitter.
- **The loss rule works.** With a 5 ms queue no delay cut ever fired; 16 loss cuts across three runs held 87% goodput at 4 ms p95. One run double-cut on each loss burst and got 75%.
- **Jitter has a cliff between 20 and 30 ms of spread.** At 20 ms nothing is lost (88%). At 30 ms netload collapses: a 21 MB file did not finish in 240 s (under 4% of the link), where the simulation had predicted 43%. Each false cut lowers the remembered rate, so they compound. A short 30 ms run confirmed the end-of-run warning appears (10.1 ms between neighbouring probes). The 30 ms case is not a bench scenario because it cannot finish inside a run.

### Head to head and stress results (measured 2026-12-18)

Before M6: other ways of sending the same upload were put through the conditions netload is judged on (`make bench-versus`), and netload was run outside the conditions it was tuned on (`make bench-stress`). Every sender is judged from the same independent measurements (`bench/netbench/versus.py`). 116 new runs, none flagged by the bench; netload's rows in the first table are the M5 runs above. Pooled report and charts: `bench/results/20261219-013427-compare/` (`versus_scorecard.png`, `versus.png`, `stress.png`, `two_transfers.png`).

Each cell is goodput as % of what the link could carry, then the added delay other traffic saw (p95). Medians; three runs per cell except CUBIC, TCP-LP and the loss column's cap, TCP-LP and fq_codel cells (one run, results far from any threshold).

| Sender | Steady | Link halves | Competing upload | Path 30 ms longer | 20 ms jitter | 1% random loss | Meets both targets |
|---|---|---|---|---|---|---|---|
| Unthrottled CUBIC (`scp`, `rsync`) | 100% / 198 ms | 100% / 380 ms | 95% / 196 ms | 100% / 197 ms | 100% / 193 ms | 46% / 0.3 ms | 0 of 6 |
| Fixed cap at 80% | 80% / 1.0 ms | 92% / 380 ms | 80% / 170 ms | 80% / 0.8 ms | 80% / 8.8 ms | 39% / 0.6 ms | 3 of 6 |
| BBR | 98% / 31 ms | 98% / 34 ms | 70% / 28 ms | 98% / 71 ms | 98% / 42 ms | 98% / 32 ms | 0 of 6 |
| Vegas | 99% / 42 ms | 99% / 45 ms | 68% / 71 ms | 93% / 43 ms | 74% / 9.5 ms | 40% / 0.6 ms | 0 of 6 |
| TCP-LP | 100% / 194 ms | 100% / 358 ms | 89% / 162 ms | 100% / 194 ms | 100% / 192 ms | 50% / 1.4 ms | 0 of 6 |
| CDG | 98% / 13 ms | 98% / 18 ms | 67% / 12 ms | 90% / 9.6 ms | 45% / 9.6 ms | 50% / 0.6 ms | 3 of 6 |
| CUBIC with `fq_codel` at the router | 99% / 0.7 ms | 99% / 1.0 ms | 83% / 0.6 ms | 95% / 0.6 ms | 99% / 9.1 ms | 44% / 0.3 ms | 5 of 6 |
| **netload** | 92% / 8.4 ms | 85% / 8.4 ms | 52% / 7.7 ms | 88% / 8.5 ms | 88% / 8.6 ms | 6% / 0.5 ms | 4 of 6 |
| netload `--crowded hold` | | | 70% / 8.8 ms | | | | |

Time until the link is 80% used again after the disturbance ends: every other sender is back within 1.2 s after the link speeds up or the competitor leaves; netload takes 8.7 s (3.3 to 9.3) after the link speeds up and 14.4 s (9.4 to 16.6) after a competitor leaves (2.1 s with `--crowded hold`).

While the competing CUBIC upload runs, other traffic waits 157 to 177 ms whatever the sender under test does (the competitor fills the queue); only `fq_codel` at the router prevents that (0.2 ms). Own share of the link meanwhile: netload 5.5%, `--crowded hold` 36.5%, BBR 10.6%, Vegas and CDG 3.9%, CUBIC 87%.

Stress runs (netload alone, one run each unless a range is given):

| Condition | Goodput | Added delay p95 | Worst moment |
|---|---|---|---|
| Baseline (20 Mbit/s, 20 ms path, 15 ms budget) | 92.1% | 8.4 ms | 40 ms |
| 100 ms path | 91.7% | 9.6 ms | 98 ms |
| 300 ms path | 90.9% | 17.8 ms | 191 ms |
| 1 Mbit/s link | 85.4% | 13.7 ms | 97 ms |
| 100 Mbit/s link | 88.8% | 8.1 ms | 35 ms |
| 5 ms budget | 92.0% | 2.0 ms | 33 ms |
| 30 ms budget | 92.2% | 17.2 ms | 45 ms |
| 5 minute transfer | 96.1% | 7.4 ms | 38 ms |
| A second netload joins at 20 s (3 runs) | first 87.7%; shares while both ran: first 91.0%, second 6.0% (5.9 to 11.9) | 7.8 ms | 38 ms |
| A BBR upload competes for 20 s (3 runs) | 59.3%; share 14.7% (6.5 to 17.7) while it ran | 8.0 ms outside it | 64 ms; path re-measured twice in every run |
| 1% random loss (3 runs) | 6.1% (5.7 to 6.6) | 0.5 ms | 5 ms |

What this says:

- **Against what people do today, netload wins clearly.** An unthrottled upload adds 193 to 380 ms for everything else; netload adds 8 ms for 8 to 15 points of throughput. A fixed cap is better on a steady link (1 ms) but fails the moment the link is slower than the cap assumed (380 ms when the link halves), and it has to be told the link's speed.
- **The only thing that beats netload across the board is `fq_codel` at the bottleneck router**, which needs control of that router. netload is for when the router cannot be changed.
- **The kernel's delay-based senders are closer than expected.** CDG carries 98% at 13 to 18 ms on a clean link, six points more than netload for 5 to 10 ms more delay; Vegas carries 99% and, in the run examined second by second, sat at 3 ms once past a 188 ms startup spike. Both need root to enable on the sending machine and both lose badly to jitter (CDG 45%, Vegas 74%, netload 88%).
- **Weaknesses found, by size.** (1) Random loss: 6% of the link where the kernel's own CUBIC, which netload runs on top of, gets 46% and BBR 98%; netload cuts on every loss. (2) Two netloads do not share: the climb is proportional to each transfer's own remembered rate and both cut on the same delay, so the latecomer stays near 1.1 Mbit/s until the first ends. (3) Recovery takes 9 to 14 s where every other sender takes about a second. (4) Goodput is 92% in a 60 s transfer and the budget is not what limits it (a 5 ms budget gives the same 92%): about five points are the startup ramp, which a 5 minute transfer spreads thin (96%), and about four are the sawtooth of 15% cuts. (5) The startup spike grows with the path (98 ms on a 100 ms path, 191 ms on 300 ms) and on slow links (97 ms at 1 Mbit/s). (6) A competing BBR upload's flat queue is mistaken for a path change twice per run.
- **Yielding to a competitor buys nothing measurable.** Delay for other traffic is the same with `--crowded hold` (157 ms) as with yielding (159 ms), while hold keeps 36% of the link instead of 5.5% and is back at full speed in 2 s instead of 14 s.

After the fixes of 2026-12-19 (next section) netload's row reads 94% / 13.6 ms, 91% / 14.1 ms, 74% / 14.2 ms (holding, now the default), 92% / 14.5 ms, 93% / 12.2 ms and 42% / 0.1 ms: still 4 of 6 by this table's 80% mark, with random loss at 42% beside CUBIC's 46%. Recovery is 3.3 s after the link speeds up and 1.6 s after a competitor leaves.

Limits of this comparison: one emulated topology (single bottleneck, FIFO, no real Wi-Fi); iperf3 sends for 60 s where netload sends a file; BBR is the 6.6 kernel's BBR v1; the fixed cap's delay after a competitor leaves (170 ms) is partly iperf3 catching up on its average rate, which `rsync --bwlimit` would not do, and its share while competing is not reliable; netload's own runs were recorded a few hours before the competitors'.

### Random loss, sharing and recovery (measured 2026-12-19)

The three largest weaknesses from the head-to-head round, fixed before M6. Six decisions were taken before building:

1. **Loss counts as overload only with delay.** Retransmits or lost probes cut the rate only when the added delay is at least a quarter of the cut threshold (2.5 ms), or when the loss is heavy.
2. **The kernel's CUBIC stays under netload.** BBR on the data socket is deferred to M7.
3. **Sharing.** The climb is in absolute terms (the return time depends on the bits per second a cut took away, not on the transfer's own rate), and a newcomer in startup keeps ramping through a cut it did not cause.
4. **Recovery.** Test the limit instead of waiting 10 s, and size each cut to the queue.
5. **Hold is the default** against a competing upload; `--crowded yield` is the option.
6. **Targets**, each over three clean runs, on top of every M5 target: the six rows below.

| Target | Before | Now | Limit | Met |
|---|---|---|---|---|
| 1% random loss: goodput | 6.1% | 42.4% (41.4 to 42.7) | ≥ 35% of the link | 3 of 3 |
| Second netload: share in its first 30 s | 6.0% | 36.6% (32.4 to 39.7) | ≥ 25% | 4 of 4 |
| Second netload: share from 90 s on | 6.0% | 46.1% (41.8 to 52.0) | ≥ 35% | 4 of 4 |
| Link speeds up: back at 80% after | 8.7 s (3.3 to 9.3) | 3.3 s (2.8 to 3.8) | ≤ 5 s | 4 of 4 |
| Competitor leaves: back at 80% after | 14.4 s yielding, 2.1 s (0.6 to 11.6) holding | 1.6 s (1.6 to 2.3) | ≤ 5 s | 3 of 3 |
| Steady link: added delay p95 | 8.4 ms | 13.6 ms (13.4 to 14.0) | ≤ 15 ms | 4 of 4 |

**Every target was met in every clean run, and every M5 target still holds.** No run was flagged by the bench's health checks. Report and charts: `bench/results/20261219-081102-compare/` (`before_after.png`, `two_transfers.png`, `control_cycle.png`).

The same runs against M5 (medians; one run where no range was needed):

| Scenario | Goodput, M5 → now | Added delay p95, M5 → now | Other |
|---|---|---|---|
| 20 Mbit/s link | 92.1% → 93.7% | 8.4 → 13.6 ms | |
| 5 Mbit/s link | 93.1% → 95.1% | 8.9 → 14.1 ms | |
| 50 Mbit/s link | 90.3% → 91.6% | 7.7 → 13.4 ms | |
| 100 Mbit/s link | 88.8% → 90.1% | 8.1 → 13.3 ms | |
| 1 Mbit/s link | 85.4% → 87.0% | 13.7 → 17.1 ms | worst moment 97 → 91 ms |
| Link at half speed for 20 s | 85.4% → 90.8% | 8.4 → 14.1 ms | back in 8.5 → 3.3 s |
| Competing CUBIC upload, hold | 70.2% → 74.4% | 8.8 → 14.2 ms outside it | share while competing 36.5% → 46.5% (38.1 to 46.6) |
| Competing CUBIC upload, yield | 51.8% → 56.9% | 7.7 → 13.7 ms outside it | share 5.5% → 8.6%; back in 14.2 → 7.8 s |
| Competing BBR upload | 59.3% → 68.5% | 8.0 → 14.0 ms outside it | share 14.7% → 33.0%; back in 1.2 s |
| Path gets 30 ms longer | 88.2% → 91.7% | 8.5 → 14.5 ms | back in 4.8 → 3.7 s |
| Jitter, 10 ms spread | 89.8% → 93.5% | 7.5 → 12.1 ms | |
| Jitter, 20 ms spread | 88.3% → 93.3% | 8.6 → 12.2 ms | |
| Queue only 5 ms deep | 87.3% → 92.1% | 4.2 → 4.4 ms | |
| 100 ms path | 91.7% → 93.4% | 9.6 → 14.7 ms | worst moment 98 ms, unchanged |
| 300 ms path | 90.9% → 92.3% | 17.8 → 18.5 ms | worst moment 191 → 199 ms |
| 5 ms budget | 92.0% → 93.7% | 2.0 → 5.4 ms | |
| 30 ms budget | 92.2% → 93.4% | 17.2 → 23.8 ms | |
| 5 minute transfer | 96.1% → 98.0% | 7.4 → 13.4 ms | |
| Two netloads, while both ran | second transfer 6.0% → 43.1% of the link | 7.8 → 14.5 ms | first transfer 91.0% → 55.9% |

The trade is visible in every row: one to five points more goodput and much faster recovery, for delay that now sits just under the budget (p95 13 to 14 ms of a 15 ms budget) instead of at half of it. That was decision 6's sixth target, taken knowingly: the budget is what the user asked for, and M5 was leaving half of it unused.

Which build the numbers come from: the last rule below (a shorter path) was added after the first three competing-upload runs took 2.7, 5.5 and 6.0 s to recover. The competing-upload rows are from the build with that rule. The other rows have their three runs from the build just before it, plus one confirming run after it for the steady link, the halved link, the route change and two transfers. In all 37 runs before the rule, the path's round trip never fell more than 0.2 ms below its value at a cut, where the rule needs 15 ms (5 ms with a 5 ms budget), so it could not have fired in them.

What was built (`core/rate_controller.hpp` describes the rules in full):

- **Loss.** A cut for loss needs delay with it (≥ 2.5 ms added), unless the loss is heavy: over 3% of at least 1,000 packets with 15 or more retransmits, or four lost probes. With 1% random loss netload now sends at whatever TCP underneath can carry (42%; the kernel's own CUBIC gets 46%).
- **Sized cuts.** A queue that has just appeared is cut by what empties it within one wait: 5% to 15%, from the delay measured plus two packets' worth. A second cut for the same queue, a cut in startup and a cut for loss stay at 15%.
- **Drain, return, test.** After a cut the rate waits until the delay is back under half the threshold (at most 1.5 s), returns to the limit along a cubic curve in K = cbrt(gap / 0.2 Mbit/s) seconds (0.5 to 3 s), then tests the limit: 1% past it, then 2%, 4% and 8%, each for one wait between cuts. Calm at 8%, the rate goes back to doubling. A step counts only if the sender really sent that fast.
- **Sharing.** At a cut, if more than half of the push past the limit got through, this transfer holds less than half the link, and its next test resumes at the step it reached instead of 1%. About one test in four starts two steps late, so two transfers cut by the same queue do not test in lockstep.
- **A newcomer keeps ramping.** In startup, a cut where at least 90% of the allowed rate was getting through does not end the doubling. Nothing is decided in a transfer's first second before the first rates are in.
- **A shorter path drops the limit.** If the path's own round trip falls by more than the budget below what it was when the limit was learned, the limit is forgotten and the rate doubles from where it is.
- **A cut that was plainly not enough does not wait** (added the same day, after the first of the limits below was measured; see "The urgent cut").
- **Hold is the default.** ABI version 6: the flag now asks for yielding, and the controller is given the time one packet takes at the current rate (`packet_ns`). The replay trace is format 2 and was re-recorded (2,000 ticks).

Where the build departs from what was decided, and why:

- **Return time.** Decided: a floor on the time to return to the limit. Built: wait for the queue to drain first, then return. The floor alone climbed back into a queue that was still there.
- **Test steps.** Decided: first step 2%, stop at 30%. Built: first step 1%, stop after 8%. At 2% the steady link's delay p95 was 14.9 ms, on the limit; and with the late starts below, a 30% stop made recovery take 5.4 s in the model.
- **Heavy loss.** Decided: over 2% of 150 packets. Built: over 3% of 1,000 packets with at least 15 retransmits. At 1% random loss, 150 packets hold three or more losses often enough to keep triggering it.
- **Added for sharing, not in the decision:** the resume rule, the late starts, and the first-second rule. Climbing in absolute terms and surviving startup were not enough: two transfers that take equal percentage steps and are cut by the same queue keep their ratio for ever (measured: the second transfer stuck at 15% and 24%).
- **Added for accuracy:** a rate that was sent for a whole step with the delay calm is the least the next limit can be (one reading of the delivered rate is only good to a few percent); the rate window is 40 packets; the startup rule compares what got through with what was allowed one round trip earlier.
- **Tried and dropped:** growing past the limit by a fixed 0.2 Mbit/s × t³ instead of percent steps. It met the sharing targets (25 to 30% early, 45% late) but raised delay on slow links (p95 14 → 18 ms at 5 Mbit/s, 26 → 30 ms at 1 Mbit/s).

What the bench taught, for later:

- **The newcomer's first measurement was wrong.** Its first rate window included the opening round trip, so what got through read 15 to 20% low and the startup rule saw a gross overload that was not there. Two of three runs parked the newcomer near 1 Mbit/s for its first 30 s. Rates are now reported only once the window opens on an acknowledged packet.
- **A competitor's queue poisons the limit.** A CUBIC upload holds the queue flat at about 170 ms; netload takes that for a longer path (as in M5), measures afresh, and then learns a limit of 5 to 8 Mbit/s on the shared link. When the competitor left, netload spent 4 s returning to and testing that limit. The path's round trip falling by 170 ms is the clearest signal available that the limit is stale.
- **Fixed-size steps and percent steps fail in opposite places.** Fixed steps equalise two transfers but are too large for a slow link; percent steps suit every link speed but preserve the ratio between two transfers. The resume rule keeps percent steps and makes the smaller transfer take more of them.
- **The model predicted the shares.** Model: 45 to 52% after 90 s at 5, 20 and 100 Mbit/s; measured 42 to 52% at 20 Mbit/s.

Limits that remain, by size:

1. **The opening ramp's spike is unchanged:** 39 ms at 20 Mbit/s, 61 ms at 5 Mbit/s, 91 ms at 1 Mbit/s, 98 ms on a 100 ms path and 199 ms on a 300 ms path, for about half a second. It is now the worst moment of every clean-link run.
2. **Any sudden slowdown costs about 200 ms for about a second.** When the link halves, other traffic waits 160 to 280 ms at the peak and over 50 ms for 1.1 to 1.6 s (nine runs). netload needs about 180 ms to see the delay at all (the estimate is the lowest probe of the last 200 ms, which is what protects it from jitter), and by then the queue holds 150 ms or more. The 2 s after a slowdown are not judged by the targets. The urgent cut below removed the worse case on top of this (a slowdown just after a cut: 398 ms for 2.5 s), not this.
3. **Slow links and small budgets run over the budget at p95:** 17 to 20 ms at 1 Mbit/s over two runs (was 13.7 ms) and 5.4 ms with a 5 ms budget. One packet at 1 Mbit/s is 12 ms of queue.
4. **A competitor's flat queue is still read as a longer path:** once per run next to CUBIC, twice next to BBR. The shorter-path rule repairs the consequence, not the misreading.
5. **Random loss is capped by TCP underneath** (42% at 1% loss; BBR carries 98%). Decision 2 deferred that to M7.
6. **A late-started test can add about a second** to a recovery (model worst case 5.0 s after the link speeds up; measured 2.8 to 3.8 s).
7. **Yielding recovers slowly** (7.8 s): the rate has fallen to the floor and has to double back from there.

#### The urgent cut

One of the four halved-link runs above was much worse than the others: an ordinary cut landed within 40 ms of the link halving, cuts are at least half a second apart, and by the next one the queue was full (398 ms by netload's own measure, packets dropped, over 50 ms for 2.5 s). The record showed that 160 ms after the cut netload could already see that half of what it was allowed was getting through.

The rule: once a full measuring window (about 200 ms) has passed since a cut, if the delay is over three thresholds (30 ms) and less than 85% of the allowed rate is getting through, cut again at once, to 85% of what gets through, and take what gets through as the new limit. Three guards: one such cut between ordinary ones; only after a cut for a fresh queue (once cuts have stopped helping, the queue may be a competitor's and holding applies); not while packets are being lost (acknowledgements stall then and what got through reads low for that reason alone).

| A link that halves just after a cut | Before | With the urgent cut |
|---|---|---|
| Model, worst of 80 moments: peak delay | 400 ms (queue full) | 254 ms |
| Model: longest time over 50 ms | 2.0 s | 1.6 s |
| Bench, one run each: peak delay | 398 ms | 214 ms |
| Bench: time over 50 ms | 2.5 s | 1.0 s |

On the bench the case came up in one of seven more clean halved-link runs (the link halved 30 ms after a cut; the urgent cut came 0.28 s after that cut). The other six, with ordinary timing, peaked at 160 to 244 ms, so the unlucky case now looks like the ordinary one. All seven met their targets (back at 80% in 2.5 to 4.1 s). Chart: `bench/results/20261219-081102-compare/urgent_cut.png`.

The rule fired nowhere else: not in any of eight other runs on this build (two transfers, competing CUBIC twice, competing BBR, route change, steady, 1 Mbit/s, 300 ms path), and its condition holds at only three moments in the 47 runs recorded before it existed (the run it was built for, and two competitors arriving just after a cut, where it cuts a quarter of a second sooner than the ordinary cut did). Those eight runs match the earlier numbers: second netload 37.9% early and 42.4% late, competitor share 45% and 57% with recovery in 1.7 and 1.3 s, route change back in 3.9 s, steady 93.7% at 14.2 ms.

Two things to know:

- **The model's competitor draws an urgent cut, the real one does not.** The model's competing upload takes its share instantly, which looks like a link that shrank; holding then keeps 10% to 30% of the link in the model (19% to 31% before), and the model check was loosened from 12% to 9%. On the bench the share next to CUBIC is 45% and 57%.
- **A first batch of these runs was set aside.** It ran while something else loaded the machine (load 1 to 3.6; three runs flagged by the bench, and unflagged ones showed the sender not keeping up 2 to 7% of the time). Its two-transfer run gave the second transfer 22.6% early, under the 25% target, with no urgent cut in it. The batch was repeated with load under 1 and the numbers above are from that repeat, except five of the halved-link runs, which are the unflagged ones from the first batch.

### M6 results (measured 2026-12-19 and 2026-12-20)

Ten decisions were taken before building, and an eleventh after the first measurements:

1. **Resume is proved, not assumed.** The receiver says how many bytes of the file it holds and their SHA-256; the sender hashes the same stretch of its own file and continues only if they match. No sidecar file.
2. **Resume is automatic**; `--no-resume` starts afresh.
3. **A lost connection is replaced automatically**: tries after 0.5, 1 and 2 s, then every 3 s, giving up after 10 minutes without the receiver's copy growing (`--retry-for`). A connection counts as lost when nothing has been acknowledged for 30 s. Refusals, and a first connection that cannot be made, are not retried.
4. **A new connection gets a new controller.**
5. **The dashboard is netload's own**: an inline panel redrawn in place, no terminal library beyond `golang.org/x/term`.
6. **It shows** progress, the rate and the added delay against the budget (each with a minute of history), the state in plain words, and the last events.
7. **Only on a terminal.** Otherwise silent as before; `--progress dash|plain|none`.
8. **Settings are a flat `key = value` file**, read by netload's own parser: flag, then environment, then file, then default.
9. **The token has its own file**, private to the user, refused if others can read it, never printed.
10. **Tests**: bench scenarios that break a transfer three ways, and Go tests for everything a partial file can be.
11. **A stuck connection is replaced as soon as echo probes show the path is back**, instead of waiting for TCP's own timer or for the 30 s in decision 3 (which stays, for when there are no probes). Taken after measuring a 10 s silence; see below.

What was built:

- **Wire protocol version 2.** HELLO (now with "resume wanted" and a random id for this run) → ACCEPT (the offset the receiver holds and its hash) → START (the offset the sender will send from: the one offered, or 0) → DATA → DONE → RESULT. An ERROR can carry a code; "busy" is the only one, and the only refusal that is retried.
- **Receiver.** The partial file is opened without following links and must be a regular file; it is emptied if the sender does not want to resume or it is longer than the file being sent. Nothing about it is revealed before the token check. The hash of an interrupted partial is remembered in memory, so a sender that reconnects is not kept waiting while the file is read again.
- **Sender.** One loop around connect-and-send. Stall detection is `TCP_USER_TIMEOUT` plus a write deadline. The sender keeps a snapshot of its running hash every 64 MB, so checking the receiver's prefix after a reconnect reads at most the last 64 MB again, not the whole file.
- **Dashboard** (`internal/tui`): eleven lines, drawn four times a second from an in-process feed; Ctrl-C erases it, restores the cursor, says the upload can be continued, and exits 130. `plain` prints a line every 5 s and on each change of phase.
- **Settings and token** (`internal/config`, `netload config`): `budget`, `crowded`, `rate`, `port`, `progress`, `retry-for`; `netload config` shows each value and where it comes from.

Added while building, not in the decisions:

- **A reconnecting sender takes over from its own dead connection.** The receiver may not have noticed yet that the old connection is gone (it waits for data that will never come), and would answer "busy". A HELLO carrying the same run id closes the old connection and takes its place; any other sender still gets "busy".
- **A verdict lost on the way back is given again.** If the connection dies after the receiver has verified and renamed the file but before the sender hears, the reconnecting sender (same run id, same size and hash) is told it arrived, instead of "already exists".
- **Telemetry** gained a `reconnect` record; the controller record gained the state `silent` and the event `restart`.
- **A silent path does not teach the controller anything** (found on the bench, below).
- **The reconnect record says why** (`"why": "path_back"` when netload gave the connection up itself).

Bench (`nl-resume-*`, judged by `bench/netbench/resume.py` from the router's byte counter and the independent probe). Every interruption comes 20 s into a 122 MB upload at about 19 Mbit/s. Times count from the moment the transfer could continue. Report and charts: `bench/results/20261220-003032-resume/` (`summary.md`, `resume.png`, `short_silence.png`).

| Interruption | File intact | Continued from | Sent twice (target 1 MB) | Sending again (target 5 s) | Back to 90% of the rate (target 10 s) | p95 added delay (target 15 ms) | Met |
|---|---|---|---|---|---|---|---|
| Sender killed, same command run 3 s later | yes | 40.2 MB, exactly the receiver's partial file | nothing | 0.3 s | 4.8 s | 13.3 ms | 1 of 1 |
| Receiver killed, started again 5 s later | yes | 40.2 MB, new connection | nothing | 1.7 s | 6.3 s | 12.9 ms | 1 of 1 |
| Path silent for 10 s | yes | 40.2 to 40.3 MB, new connection | 0.52 to 0.59 MB | 0.3 s, three times | 4.8, 4.9, 4.9 s | 12.8 to 13.2 ms | 3 of 3 |
| Path silent for 16 s | yes | 40.3 MB, new connection | 0.39 MB | 0.3 s | 4.9 s | 12.9 ms | 1 of 1 |
| Path silent for 45 s | yes | 40.2 MB, new connection | 0.52 MB | 1.5 s | 6.1 s | 14.1 ms | 1 of 1 |

The kills and the 45 s silence were also run on the three earlier builds of this round with the same outcome (sender killed: 4.7 s each time; receiver killed: 6.3 s each time; 45 s silence: 4.9, 5.4 and 5.6 s). The target for bytes sent twice was set at 4 MB before measuring and is now 1 MB. On the final build the earlier scenarios still meet their targets (one run each: steady 93.6% at 13.7 ms, halved link back in 3.1 s, competitor gone 2.2 s, 1% loss 41.3%).

#### The short silence

A silence short enough for the connection to survive was the worst case, and took three steps to fix (`short_silence.png`).

| A path silent for 10 s | Sending again | Back to 90% of the rate |
|---|---|---|
| First build | 4.9 s | 23.5 s |
| Controller left alone, then restarted | 4.7 to 5.8 s | 9.4 to 10.5 s (2 of 3 runs within 10 s) |
| Connection replaced when probes return | 0.3 s | 4.8 to 4.9 s (3 of 3) |

1. **The controller spent the silence cutting**: 19 Mbit/s down to 0.4, first for "loss", then for having no measurements, and then crawled. Now, while data is waiting and nothing has been acknowledged for 2 s, the controller is not run at all; when acknowledgements return it is replaced by a fresh one (decision 4, applied to a connection that survives).
2. **The restart was read as heavy loss.** Everything that was in flight is sent again within half a second of the path's return (103 packets on the bench), and the fresh controller cut twice for it (measured: 15.3 and 17.6 s with the restart alone). Those retransmissions are now counted as the silence's.
3. **What was left was TCP's timer.** After the path returns, the connection sends nothing until its next retransmission attempt, and those double their spacing: roughly 0.2, 0.7, 1.6, 3.5, 7 and 14.5 s after the silence began. A 10 s silence waits until about 14.7 s, and in general the wait can be as long as the silence itself. netload's echo probes are answered within a fraction of a second of the path returning. So (decision 11, `internal/transfer/pathwatch.go`): when packets are in flight, nothing has been acknowledged for 2 s, the kernel has timed out and retransmitted at least once, and five probes sent since then have been answered, the connection is closed and a new one made with no wait. On the bench the old connection was given up 0.10 to 0.12 s after the path returned and data was flowing 0.3 s after it.

Things to know:

- **Without probes the short silence is as it was at step 2**: `--no-probes`, or a network that drops UDP, leaves the connection waiting on TCP's timer (4.7 to 5.8 s after a 10 s silence), and the 30 s stall timeout is the backstop. Rules 1 and 2 still apply.
- **A receiver that stops reading does not count as a stuck path.** Its kernel still acknowledges, nothing is retransmitted, and the connection is left alone however long that lasts.
- **A silence longer than 30 s comes back less evenly** (0.2 to 1.5 s over four runs) than a shorter one (0.3 s): by then the connection has been given up, no probes are running, and a new connection is tried every 3 s.
- **Every return to speed is a full startup ramp**, about 4.6 s on this link, with the ramp's one overshoot (peaking at 34 to 40 ms). Starting the new controller from the rate the old one had reached was noted as a later refinement at decision 4.
- **A receiver that loses power** may hold fewer bytes than it had acknowledged; the hash check catches that and the worst case is sending the file again. Checkpointing is not built.
- **The 1.7 s after a receiver restart is the retry schedule.** The tries came 0.5, 1.5, 3.5 and 6.5 s after the connection was lost; the receiver was back at 5.1 s, so the fourth try found it, and checking the 40 MB it held took the remaining 0.15 s (a restarted receiver has forgotten the hash and reads the file).
- **The replacement itself has no Go test end to end.** The rule is tested alone (`pathwatch_test.go`); a loopback connection never retransmits, so only the bench exercises the whole path.

### M7 results (built 2026-12-25)

Ten decisions were taken before building:

1. **The two ends meet over SSH, and then talk directly.** `netload send file host:path` runs the user's own `ssh host netload recv --once …`. The receiver prints one line back through SSH (a port and a one-time secret) and the upload goes straight to that port, as mosh does. No SSH library, no tunnel: a tunnel would put the upload inside SSH's own flow control, where it cannot be paced or measured. A standing receiver (`netload recv --dir`, reached with `send --direct`) stays as a second mode.
2. **Encryption is TLS 1.3 from Go's standard library**, with a throwaway certificate.
3. **Identity is the shared secret, proved both ways and tied to the TLS session.** Each end sends a keyed hash over a value that TLS derives from that one session's keys; the secret never crosses the wire, and a proof made for one session is useless in another. The same mechanism serves both modes: a random 256-bit secret per upload over SSH, the user's token with `--direct`. `netload config token new` makes a random token; `recv` refuses one shorter than 16 characters.
4. **No unencrypted mode at all.** Protocol version 3 is always encrypted, on the bench too.
5. **Echo probes are signed.** Every probe and reply carries a signature under a key derived from the session. "Valid signature" replaces "same IP address" as the responder's rule. Nothing unsigned is answered and no answer is larger than its request.
6. **Ports and addresses.** A one-shot receiver takes the first free port from 7420 to 7439, the same number for TCP and UDP, or the one `--port` names, and listens only on the address the SSH connection arrived at.
7. **The one-shot receiver** detaches from SSH, exits when its work is over, takes its path the way scp does (fixed at start, so the wire cannot name another file), refuses an existing file unless `--overwrite`, and locks the partial file.
8. **netload must be installed on the server.** `make static` builds one file with nothing to install beside it; `--remote-path` says where it is. No automatic copying.
9. **BBR on the data connection is an option** (`--cc bbr`), to become the default only if the bench earns it: at least 80% goodput at 1% random loss, and no existing target missed.
10. **The real-network test**: this laptop over Wi-Fi to a real server, netload against scp in alternating runs with an independent referee, targets p95 added delay at most 30 ms and at least 75% of scp's goodput, and a real call taken during one run.

What was built:

- **`internal/secure`.** `Client` and `Server` wrap a TCP connection in TLS 1.3 and run the proof: the client sends `HMAC(secret, "client" | exporter)`, the server checks it and answers with `HMAC(secret, "server" | exporter)`. The client proves itself first, so a stranger who connects learns nothing to test guesses against. A verdict byte is believed only together with a valid proof. A relay that terminates TLS on both sides and passes the proofs along is refused by both ends (tested). Both ends also derive a second value from the session: the key that signs their echo probes.
- **Wire protocol version 3.** The token left HELLO. A new last frame, BYE, tells the receiver the verdict was heard. An ERROR with the code "abandon", sent on a connection of its own, tells a one-shot receiver its sender has given up.
- **The socket stays in reach.** The sender writes through TLS but keeps the TCP socket for what only it knows: `TCP_INFO`, pacing, `TCP_USER_TIMEOUT`, and the hard close the path watcher uses.
- **Whole packets, still.** TLS adds 22 bytes to every record. The pacer now counts bytes as they go on the wire and shortens each write by its record's overhead, so a hand-off is still a whole number of packets. Without that, every hand-off of two packets would have been two full packets and a 22-byte third.
- **Probe packets, version 2.** Bytes 40 to 63, which were zero, now hold the first 24 bytes of an HMAC-SHA256 over the rest. The responder checks the signature before it counts anything, answers each sequence number once (a window of 64, as IPsec does), then applies the rate limit. The prober ignores replies that are not signed.
- **The one-shot receiver** (`cmd/netload/once.go`). The command SSH runs resolves the destination, checks it can be written, opens the sockets, starts a second process in a session of its own that inherits them, waits for it to say it is serving, prints the line and exits; SSH returns at once. The secret reaches the second process over a pipe, never a command line. It exits when the file is verified and BYE has arrived, when it hears "abandon", after a minute if no sender ever proves itself, or after the sender's `--retry-for` plus a minute of silence.
- **The SSH side of the sender** (`cmd/netload/ssh.go`). Everything from the user that reaches the remote shell is single-quoted, and the destination comes after `--`; a host that begins with a dash is refused. Exit statuses become messages: 127 is "netload was not found on host" with what to do about it, 255 is SSH's own failure, and the receiver's own refusals ("already exists", "not a directory") come back in the announcement and are shown as they are.
- **CLI.** `send` has `--direct`, `--overwrite`, `--remote-path`, `--ssh`, `--remote-log` and `--cc`; `--port` pins the receiver's port over SSH. `netload config token new`. Settings `cc`, `ssh`, `remote-path`.
- **`make static`**: 5.9 MB, statically linked, no shared libraries.

Changed or added while building, not in the decisions:

- **Which address to connect to.** The decision was "the address the server reports". Most cloud machines know themselves by a private address that means nothing to the sender, so the sender first tries the host name SSH itself resolved (`ssh -G`, which contacts nothing), then the address the server reported. Trying both is safe: whoever answers must prove the one-time secret.
- **BYE.** The plan was to take the sender's TLS goodbye as "verdict heard". Go's TLS reports a connection that simply broke at a record boundary the same way as a clean close, so that would have counted a lost verdict as heard. A test caught it; BYE is the fix.
- **"Abandon".** Over SSH every run of `send` starts its own receiver, so a receiver is only of use to the one sender process that started it. A sender that is interrupted or fails now says so, and the receiver exits instead of waiting ten minutes. The partial file stays for the next run to continue.
- **At most 32 connections may be part-way through the handshake at once**, to bound what strangers can make a receiver compute.
- **`--cc` is checked on this machine before anything is started on the server.**

Tests: all ten Go packages with tests pass under the race detector, and the C++ core's five. New: the proof (right secret, wrong secret, a relay in the middle, a stranger answering, TLS 1.2 refused); signed probes (unsigned, wrong key, altered, replayed, another session's key; rate limit not spent by forgeries; forged replies ignored); the single-file receiver, the lock between two receivers, BYE and abandon; the destination rules; record-aligned pacing checked against what reaches the socket; remote commands run through a real shell with hostile file names; and two end-to-end tests that run a real sender against a stand-in for SSH, one of them interrupted and run again.

Things to know:

- **The server needs netload installed and one of twenty ports open, TCP and UDP.** A server reachable only through a jump host cannot be used yet.
- **With `--direct`, the token is the whole defence.** Someone able to intercept a sender's connection gets one proof to test guesses against, offline; a random token (`token new`) makes that useless, a short memorable one does not. Hence the 16-character floor.
- **A system that kills a user's processes at logout** (`KillUserProcesses=yes` in systemd-logind; not the default on the common distributions) would take the detached receiver with it.
- **The file lock is Linux only.**

### After the core (not planned in detail)

- Daemon with several transfers sharing one latency budget.
- Downloads, with the remote side running the controller.
- `netload run -- <command>` for programs netload doesn't own (cgroups and traffic control; needs root).
- Parallel connections; C++ epoll data plane.

## Risks and how the plan handles them

| Risk | Effect | Handling |
|---|---|---|
| Noisy RTT (Wi-Fi jitter, delayed ACKs) | False backoffs, low throughput | Filter with short-window minimum; M5 jitter scenario |
| Baseline is wrong (transfer starts on a busy link, or network changes) | Budget measured from the wrong zero | Windowed minimum that expires; brief periodic slow-downs to re-measure; M5 baseline-shift scenario |
| Bottleneck drops instead of queueing | No delay signal to react to | Use delivery-rate plateau and retransmits as a second signal (M5) |
| Bottleneck isolates flows (fq_codel / CAKE router) | netload backs off though others aren't hurt | Harmless but conservative; probe signal reveals it; note as known limitation |
| Kernel send buffer hides pacing | Wire rate differs from paced rate | Small send buffer / `TCP_NOTSENT_LOWAT`; optionally `SO_MAX_PACING_RATE` |
| cgo complicates builds | No easy cross-compiling | Accept for v1; keep the C ABI tiny |
| WSL2 adds its own NAT hop | Extra jitter in M7 real-network tests | Bench runs entirely inside WSL (unaffected); for M7 also test from native Linux if available |

## Environment

- **Toolchain (Ubuntu 24.04 in WSL):** g++ 13.3, Go 1.22.2, CMake 3.28.3, make, git, iperf3 3.16, `tc`, `ip`, python3.
- **Build output** goes to `~/.cache/netload-build` on the WSL filesystem (see `BUILD_DIR` in the Makefile), so nothing built is synced or committed.
- **Folder location:** the source is inside OneDrive, which also syncs `.git`. That is slow and can occasionally corrupt a repository; moving the project out of OneDrive remains an option.
