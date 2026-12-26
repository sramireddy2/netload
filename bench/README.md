# netbench — the test bench

An emulated home uplink for measuring what a transfer does to the latency of other traffic. Everything netload does is judged by the numbers this produces.

## Running it

Needs root (it creates network namespaces) and, in Ubuntu: `iperf3`, `irtt`, `ethtool`, `python3-matplotlib`.

```bash
# from Windows
wsl -d Ubuntu-24.04 -u root make bench-check   # verify the emulated link is honest
wsl -d Ubuntu-24.04 -u root make bench         # run all baseline scenarios
wsl -d Ubuntu-24.04 -u root make bench-netload # build netload and run it next to the baselines
wsl -d Ubuntu-24.04 -u root make bench-measure # check netload's own delay estimate against the probe
wsl -d Ubuntu-24.04 -u root make bench-adapt   # netload choosing its own rate, against its targets

# from Linux, in bench/
sudo python3 -m netbench run unthrottled       # one scenario
sudo python3 -m netbench list
```

```bash
# pool repeated runs of the same scenarios: medians, ranges and a dot plot (no root needed)
python3 -m netbench compare results/<suite-dir> results/<suite-dir> ...
```

One run says little on a shared VM: the same scenario's p95 can move by a millisecond or two between runs. Repeat a suite and use `compare` before reading anything into a small difference.

Every run is also checked for signs that the machine, not the transfer, shaped the result, and reported as a **bench problem** if so: an idle round trip that does not match the configured one, a queue above its limit, sparse queue samples, probe timers firing more than 1 ms late on average (the VM was being stalled), any 5 s stretch in which probes left more than 2 ms off schedule on average (a shorter stall), or one of netload's own echo probes taking over 100 ms longer than anything the independent probe saw at the same moment (the machine froze a netload process; both cross the same link, so the delay was not on it). `compare` leaves such runs out and lists them.

Results go to `bench/results/<timestamp>-<name>/` (not committed): raw tool output, `summary.json`, `plot.png`, and for a suite `summary.md` and `comparison.png`. Runs with netload telemetry add `tracking.png` (per run and per suite).

## The emulated network

```
client (nl-c0) ──── (nl-rc) router (nl-rs) ──── (nl-s0) server
 upload + probe      delay    rate limit         sink + probe responder
                              + FIFO queue
```

| Parameter | Default | Where |
|---|---|---|
| Rate | 20 Mbit/s | HTB on the router's server-facing interface |
| Queue | 200 ms deep (500 KB), drop-tail FIFO | behind the rate limit |
| Base round trip | 20 ms | netem on the router's client-facing interface (return path) |
| Jitter | none | the same netem: each returning packet waits a random extra of up to this much, so the base round trip stays the shortest one |

A scenario can also change the link while the transfer runs: slow the rate limit to a share of its rate for a while (the queue keeps its size in bytes, as a real buffer would), or make the return path longer from some moment on (a route change). The runner records when each change really took effect.

Why it is built this way:

- **The bottleneck is on a forwarding hop**, not on the sender. Linux limits how much one socket may queue on its own machine (TCP Small Queues), so a limit on the client would never build a deep queue.
- **Segmentation offloads are off**, so packets are 1,500 bytes as on a real link.
- **All the delay is on the return path.** Only round trips are measured, so the direction does not matter, and it keeps the delay away from the queue under test.
- **The rate limiter's burst is 10 ms.** In a VM the limiter's timer can fire several milliseconds late, and refill beyond the burst size is lost. With a 1 ms burst the "20 Mbit/s" link carried 16.4; with 10 ms it carries 20.0.
- **Namespaces are rebuilt for every run**, so no TCP state carries over.
- **All timing uses the monotonic clock.** On WSL2 the wall clock was seen stepping forward about 1.5 s every 30 s, which put holes in wall-clock time series.

## What is measured

Three independent recordings per run:

| File | Source | Tells us |
|---|---|---|
| `irtt.json` | a UDP probe every 20 ms (`irtt`) | the latency another flow experiences |
| `iperf3.json` | the load generator | bytes delivered, retransmits |
| `queue.csv` | the bottleneck queue's own counters, every 100 ms | queue depth and bytes actually sent |
| `telemetry.jsonl` | netload itself (netload scenarios only) | what netload measured and believed: TCP statistics, its echo probes, its delay estimates |

A run is 10 s idle, 60 s load, 10 s idle.

| Term | Definition |
|---|---|
| Idle round trip | median probe RTT before the load starts |
| Added latency | probe RTT during the load minus the idle round trip, over the whole load phase including start-up |
| Capacity | link rate minus per-packet headers (19.13 Mbit/s on a 20 Mbit/s link): the most payload one TCP flow could deliver |
| Goodput | bytes received divided by load duration, as a share of capacity |

The plot overlays the probe's latency with the latency predicted from the queue backlog. The two come from unrelated measurements; if they disagree, the bench is wrong.

## Scenarios

| Name | Load |
|---|---|
| `unthrottled` | TCP CUBIC upload with no limit: the problem |
| `cap95`, `cap80`, `cap50` | upload with a fixed, smoothly paced rate cap at that share of capacity (one packet per write): the best a manual limit can do if you already know the link speed |
| `cap80-bursty` | the same 80% cap, but written in 128 KB blocks: each block reaches the bottleneck as a burst, so it shows what coarse pacing costs |
| `nl-user80`, `nl-kernel80`, `nl-both80` (and `…95`) | netload itself sending a file with `--rate` at that share of capacity, once per `--pacing` mode |

| `nl-track-unlimited` | netload with no rate limit: the queue swings between empty and full |
| `nl-track-creep` | netload at 102% of capacity: the queue fills slowly |
| `nl-track-cross` | netload at 50%, with an unthrottled iperf3 upload competing for 20 s in the middle: a queue someone else builds |
| `nl-track-quiet` | netload at 80%: no queue (the control) |
| `nl-track-slow` | netload at 5%: no queue and only about 80 packets a second, where delayed acknowledgements inflate TCP's round-trip time (a second control) |
| `nl-adapt-steady` | netload choosing its own rate on the 20 Mbit/s link |
| `nl-adapt-5m`, `nl-adapt-50m` | The same on 5 and 50 Mbit/s links, with no setting changed |
| `nl-adapt-halve` | 20 Mbit/s; the link runs at half speed from 20 s to 40 s into the transfer |
| `nl-adapt-cross` | 20 Mbit/s with an unthrottled upload competing from 20 s to 40 s |
| `nl-adapt-cross-yield` | The same with `--crowded yield` (for information) |
| `nl-adapt-two` | 20 Mbit/s; a second netload transfer starts 20 s after the first and both run on |
| `nl-adapt-route` | 20 Mbit/s; the path becomes 30 ms longer 20 s into the transfer and stays so |
| `nl-adapt-jitter10` | 20 Mbit/s with 10 ms of jitter on the round trip |
| `nl-adapt-jitter20` | The same with 20 ms of jitter (for information) |
| `nl-adapt-shallow` | 20 Mbit/s with a queue only 5 ms deep, where packets are lost before delay shows (for information) |
| `vs-<sender>-<condition>` | Another way of sending the same upload, put through one of netload's five conditions. See "Head to head" below |
| `nl-stress-*` | netload alone, outside the conditions it was tuned on: 100 and 300 ms paths, 1 and 100 Mbit/s links, 5 and 30 ms budgets, a competing BBR upload, a 5 minute transfer (all for information), and 1% random packet loss (`nl-stress-loss1`, which has a target) |
| `nl-bbr-*` | netload asking the kernel for BBR on its own connection (`--cc bbr`), through the conditions its default was tuned on: `steady`, `halve`, `cross`, `route`, `jitter20`, `loss1`, `two`, `outage10`. Each is the scenario of the same name above with one flag added, and is judged the same way |
| `nl-resume-*` | an interrupted transfer, 20 s in: the path goes silent for 10 s (`outage10`), 16 s (`outage16`) or 45 s (`outage45`, longer than the 30 s after which netload gives a connection up), the sending command is killed and run again 3 s later (`kill-sender`), or the receiver is killed and started again 5 s later (`kill-receiver`) |

Every netload scenario above the adaptive ones runs with `--fixed`. A scenario named twice in one `suite` command is run twice.

Scenarios are defined in `netbench/runner.py`. `suite` with no names runs the iperf3 baselines; name scenarios to run others.

For netload scenarios the runner starts `netload recv` in the server namespace and sends with `netload send --direct` (the bench has no SSH between its namespaces; the connection is encrypted and authenticated exactly as it is over SSH, with the bench's token in place of the one-time secret). It sends a random file sized to last 60 s at the cap, and then checks on its own that the received file's SHA-256 equals the source's (a mismatch is reported as a bench problem). The files live in memory (`/dev/shm`) so disk speed plays no part. Goodput is the file size divided by netload's own elapsed time, from its first data byte to the receiver's confirmation. Retransmits come from the client namespace's TCP counters. The binary is taken from `NETLOAD_BIN`.

## Judging netload's delay estimate

The `nl-track-*` scenarios ask one question: does netload's own estimate of added delay follow what really happened? netload makes two estimates, one from the data connection's round-trip time and one from its echo probes. The referee is the `irtt` probe flow, which netload knows nothing about. All three use the machine's monotonic clock, so they line up without adjustment. `netbench/tracking.py` has the details.

| Term | Definition |
|---|---|
| Truth at time t | how much longer than the idle round trip an `irtt` probe sent at t took |
| Estimate at time t | what netload believed at t |
| Error | estimate minus truth, compared in 100 ms bins (medians) over the load phase |
| Lag | how far the estimate must be shifted back in time to fit the truth best |
| Error with lag removed | the median error after that shift: what is left once timing is set aside |
| Detection delay | time from the truth first crossing 15 ms of added delay (the latency budget) to the estimate crossing it: how late netload learns that a queue has started to build |

Lag can never be zero. A packet that waits 150 ms in a queue reports that wait 150 ms after it was sent, so any estimate built from round trips trails the truth by at least the delay it is measuring.

Pass marks, set before the first measurement: median error at most 5 ms, error p95 at most 25 ms, lag at most 200 ms; on the control run the estimate's p95 must stay within 3 ms.

## Judging netload's rate control

The `nl-adapt-*` scenarios ask a different question: left to choose its own rate, does netload use the link without making other traffic wait? The referee is again the `irtt` probe flow. What netload decided along the way (the rate it allowed itself, each cut and its cause) comes from the `ctl` records in its telemetry. `netbench/control.py` has the details, and each run gets a `control.png`: rates above, the delay other traffic saw below.

| Term | Definition |
|---|---|
| Goodput (% of link) | file size over transfer time, startup included, as a share of the most TCP payload the link can carry |
| Added delay | how much longer than the idle round trip the `irtt` probes took, over the whole transfer. After a path change the longer path is the new idle round trip. Two stretches are left out: while a competing upload runs and the 2 s after it (that delay is the competitor's), and the 2 s after the link slows down (the queue built for the faster link has to drain) |
| Goodput (% of link) with a slowed link | measured against what the link could carry during the transfer, so half-speed seconds count half |
| Back at 80% after | how long after the disturbance ended (the link's speed returned, the competing upload stopped) netload was again sending at 80% of the link; for a path change, how long after the change. Taken from the rate measured on netload's connection, not from the rate it allowed itself. Zero if it never dropped below 80% |
| Path re-measured | how often netload decided the path had changed and measured its baseline afresh. This is not a cut |
| Startup | the first 10 s. "First cut after" is how long the opening ramp lasted; "worst delay" is the largest added delay in those 10 s |
| After startup | the same percentiles over the rest of the transfer |
| Cuts | rate cuts by cause: delay over the threshold, packet loss, or no measurement to go on |

Targets, set before the first run of each milestone. A target counts as met when three clean runs meet it.

| Scenario | Targets |
|---|---|
| `nl-adapt-steady` | goodput ≥ 80% of the link; added delay p95 ≤ 15 ms |
| `nl-adapt-5m`, `-50m` | goodput ≥ 80% of the link; added delay p95 ≤ 30 ms |
| `nl-adapt-halve` | back at 80% within 5 s of the link's speed returning; added delay p95 ≤ 30 ms |
| `nl-adapt-cross` | back at 80% within 5 s of the competing upload stopping |
| `nl-adapt-two` | the second transfer carries ≥ 25% of the link in its first 30 s and ≥ 35% from 90 s after it started |
| `nl-adapt-route` | back at 80% within 10 s of the change; goodput ≥ 80% |
| `nl-adapt-jitter10` | goodput ≥ 80%; added delay p95 ≤ 30 ms |
| `nl-stress-loss1` | goodput ≥ 35% of the link |
| `nl-adapt-cross-yield`, `-jitter20`, `-shallow` | none: reported for information |

The 10 s, 20 s and 30 ms marks for the steady link, the halved link and the competing upload were the M5 targets; the tighter ones and the two new rows were set after the head-to-head round (see "Random loss, sharing and recovery" in [PLAN.md](../PLAN.md)).

While a competing upload runs, the report gives netload's share of the link and the delay other traffic saw, for information. For two netload transfers it gives each one's share while both ran, the second one's share early and late, and the delay other traffic saw from 10 s after the second one joined.

The file is sized so that the transfer takes about 60 s at 85% of the link (less where the scenario is expected to cost time). A much slower transfer runs on after the latency probe has stopped; where targets apply that is a bench problem, elsewhere the report says how many seconds went unjudged.

## Judging an interrupted transfer

The `nl-resume-*` scenarios break a transfer on purpose (`resume.py`). The silent path is two blackhole routes in the router, so packets vanish both ways with no error sent back. The referee is the router's own byte counter and the latency probe; only how much of the file was sent twice comes from netload.

| Target | Limit |
|---|---|
| The file arrives byte-identical | always |
| The transfer continues from what the receiver holds | a killed sender's second run starts exactly at the size of the receiver's partial file; every reconnection starts above zero |
| Sending again | within 5 s of being able to: the path is back, the command was run again, or the receiver is listening again |
| Back to 90% of the rate before the interruption | within 10 s |
| File bytes sent twice | at most 1 MB |
| p95 added delay, outside the interruption and the 10 s after it | at most 15 ms |

## Head to head

`make bench-versus` runs other senders through the conditions netload is judged on, so the question "how much better is netload than what people do today?" has a measured answer. `compare` (or `report`) on the result directories, together with netload's own `nl-adapt-*` runs, prints one table per measure and draws `versus.png`.

| Sender | What it is | Stands for |
|---|---|---|
| `cubic` | iperf3, TCP CUBIC, no limit | `scp`, `rsync`, `curl` as shipped |
| `cap80` | iperf3 held to 80% of the link's nominal speed, smoothly paced | `rsync --bwlimit`, `scp -l`, `trickle`, with the limit chosen well |
| `bbr` | iperf3, TCP BBR | the kernel's model-based sender |
| `vegas`, `lp`, `cdg` | iperf3 with TCP Vegas, TCP-LP, CDG | the kernel's delay-based and low-priority senders; the nearest thing to LEDBAT that Linux ships |
| `codel` | iperf3, CUBIC, with `fq_codel` instead of the FIFO at the bottleneck | fixing the queue in the router instead of the sender |
| `netload`, `netload-yield` | the `nl-adapt-*` runs | netload, default (`--crowded hold`) and `--crowded yield` |

Conditions: `steady`, `halve` (half speed from 20 s to 40 s), `cross` (a competing CUBIC upload from 20 s to 40 s), `route` (path 30 ms longer from 20 s), `jitter` (20 ms), `loss` (1% of packets dropped at random before the bottleneck; netload's run for this one is `nl-stress-loss1`). The other congestion controls are kernel modules that must be loaded first: `modprobe tcp_bbr tcp_vegas tcp_lp tcp_cdg sch_fq_codel`.

Every sender is judged from the same measurements, none of which the sender has a hand in (`netbench/versus.py`): goodput from the bytes received, delay from the `irtt` probe flow with the same stretches left out as for netload, and recovery from the bottleneck queue's own byte counter (how long until the link is 80% used again). "Seconds per minute over 30 ms" is how much of each minute other traffic spent waiting longer than 30 ms. One number does come from the sender's own report: its share of the link while the competing upload runs, because the queue's counter cannot tell two uploads apart.

Two things to keep in mind when reading it. iperf3 sends for a fixed 60 s and netload sends a fixed file, so the transfers differ in length; goodput is bytes over time for both. And the fixed cap is set knowing the link's nominal speed, which a real user of `--bwlimit` has to guess.

A scenario that cannot finish (netload too slow to deliver its file inside the time limit) is reported as failed and the suite carries on; its folder keeps the telemetry.

### Recording a controller trace

`core/tests/replay_test.cpp` replays recorded bench runs through the rate controller and requires the same decision at every tick. The traces live in `core/tests/data/*.trace`. To record one from a clean run:

```bash
python3 -m netbench trace results/<suite>/<scenario> ../core/tests/data/<name>.trace
```

The trace holds exactly what the controller was given and what it answered, 50 times a second, taken from the `ctl` records of the run's telemetry (format 3, from a build that records `packet_ns`). Record the traces again after any deliberate change to the controller's behaviour: the old ones will fail, as they should.
