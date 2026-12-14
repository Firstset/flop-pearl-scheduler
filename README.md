# FLOP and Pearl Scheduler

Mine Pearl on the GPU of a FLOP miner while FLOP is idle, without putting FLOP at risk.

A FLOP miner keeps a model loaded on its GPU and waits for sessions. Between sessions the GPU does nothing. The scheduler gives that idle time to a Pearl miner and takes it back when FLOP has work. It sits between the FLOP worker and its inference backend, so it sees every GPU request before the backend does.

![Architecture: the scheduler sits between the FLOP worker and the FLOP backend, and controls the Pearl miner container on the same GPU](docs/images/architecture.svg)

Before the scheduler forwards a FLOP request, it freezes Pearl (`throttle` mode) or kills it and verifies that it has left the GPU (`kill` mode). It never stops, restarts or unloads anything of FLOP's. If it cannot establish the state of FLOP, Docker or the GPU, it stops Pearl and does not restart it.

It runs unattended: it recovers by itself after a restart of the host or of any service, and it has a dry-run mode, a kill switch and Prometheus metrics. The whole thing is one static Go binary of about 8 MB and one YAML file.

## Overhead

Measured on two FLOP miners (an RTX 5060 Ti with a small model, an RTX PRO 6000 Blackwell with Qwen3-14B filling the GPU) and with a local micro-benchmark. Details, conditions and what was not measured: [docs/benchmarks.md](docs/benchmarks.md).

The two modes differ in what a FLOP request does to a mining Pearl:

- **`kill`** removes the Pearl container. FLOP has the whole GPU, and Pearl is started again after FLOP has been idle for two minutes.
- **`throttle`** freezes the Pearl container in place. It keeps its process, its GPU memory and its connection to the pool, and mines again 5 s after the last FLOP request.

In `throttle` mode the scheduler can also thaw Pearl for a moment at regular intervals while FLOP is busy: for `throttle_on` once per `throttle_period`, by default 100 ms every 5 s. A thaw lets the miner answer its pool and keep about a tenth of its hashrate. It also slows the FLOP turn it falls into, when the model fills the GPU. A longer thaw gives Pearl more hashrate and FLOP fewer tokens per second, at close to one for one: up to 46% of the hashrate, for a FLOP turn that takes twice as long. With `throttle_on: 0` there is no thaw: FLOP gets the whole GPU, and Pearl stays frozen and silent for the whole of the FLOP work. [docs/design.md](docs/design.md#what-a-thaw-is-for) explains the trade and how to tune it.

| | `kill` | `throttle`, 100 ms thaw every 5 s | `throttle`, no thaw (`throttle_on: 0`) |
| --- | --- | --- | --- |
| Proxy hop, every request | about 0.06 ms | about 0.06 ms | about 0.06 ms |
| Extra wait when Pearl is mining, once per burst | 240 to 263 ms | 23 to 67 ms. About one freeze in seven took longer, up to 1.4 s | the same freeze |
| Slowdown of the FLOP turn itself | none: Pearl is gone | none measurable with a small model. With a model that fills the GPU, 14 to 15% on a turn longer than the period | with a model that fills the GPU, the first turn of a burst is 0.03 to 0.67 s longer. After that, none |
| Pearl during the turn | off | 10 to 12% of its hashrate | frozen: no hashrate, no answers to the pool |
| Pearl after the turn | restarted after a 120 s cooldown | full rate 5 s later, same process | thawed 5 s later, same process |

With no thaw, the only cost to FLOP is at the start of a burst: the freeze, and then the rounds Pearl had already queued on the GPU, 0.43 s in the median. Every later turn ran as fast as on a GPU without Pearl, to within two hundredths of a second, over ten minutes of continuous work. The price is the tenth of its hashrate that Pearl would keep while FLOP is busy. The pool tolerated a frozen miner for almost eleven minutes; a longer freeze was not tried.

The throttle settings can be changed in the running scheduler, without a restart and without disturbing FLOP:

```bash
curl -s -X POST '127.0.0.1:9469/admin/throttle?throttle_on=0'      # no thaw while FLOP is busy
curl -s -X POST '127.0.0.1:9469/admin/throttle?throttle_on=100ms'  # back to a 100 ms thaw per period
```

A change made this way lasts until the next restart. To keep it, write the same values in the config file: [docs/operations.md](docs/operations.md#changing-the-throttle-at-run-time).

The scheduler itself uses no GPU. Its largest cost is sampling GPU use per process once a second for the metrics, which takes about 12% of one CPU core. You can slow the sampling down or switch it off.

`make bench` repeats the proxy micro-benchmark on your machine.

## Dashboard

The repository includes a Grafana dashboard, [`dashboards/flop-pearl-gpu-sharing.json`](dashboards/flop-pearl-gpu-sharing.json), built on the scheduler's own metrics.

![Grafana dashboard: who has the GPU, time by scheduler state, GPU use by process and whole-card activity](docs/images/dashboard.png)

This is a miner in `throttle` mode over about 100 minutes. Pearl (orange) had the GPU for 95.2% of the time and FLOP (blue) for 4.8%. The two blue stretches are bursts of FLOP turns, during which Pearl was frozen (`PEARL_THROTTLED`, yellow) and came back by itself. [docs/metrics.md](docs/metrics.md) explains each series.

## Quick start

You need a Linux host with an NVIDIA GPU, Docker with the NVIDIA Container Toolkit, and a running FLOP miner (worker and backend containers). The full procedure, including the order that keeps FLOP safe during the rollout, is in [docs/deployment.md](docs/deployment.md).

### Install script

On the miner host, as root:

```bash
curl -fsSL https://github.com/Firstset/flop-pearl-scheduler/releases/latest/download/install.sh -o install.sh
bash install.sh --pearl-address prl1...
```

The script checks the host, downloads the latest release and verifies its checksum, writes a config file with the values it can read from the host, starts the scheduler under systemd (or the run script where there is no systemd) in `dry_run`, and checks that it is healthy. Run again later, it upgrades: it backs up what is there, waits for a moment without a FLOP request, and puts the old version back when the new one fails its checks. `bash install.sh --check` only runs the checks. Details: [docs/deployment.md](docs/deployment.md#the-install-script).

### Binary with systemd, by hand

Download `flop-pearl-scheduler-linux-amd64` (or `-arm64`) and `SHA256SUMS` from the [latest release](https://github.com/Firstset/flop-pearl-scheduler/releases/latest). To build them yourself instead, run `make linux` on any machine with Go 1.23 or later.

```bash
# on the miner host, as root, in a checkout of this repository
sha256sum -c SHA256SUMS --ignore-missing
install -m 0755 flop-pearl-scheduler-linux-amd64 /usr/local/bin/flop-pearl-scheduler
install -d /etc/flop-pearl-scheduler
install -m 0600 config.example.yaml /etc/flop-pearl-scheduler/config.yaml    # then edit it
install -m 0644 deploy/systemd/flop-pearl-scheduler.service /etc/systemd/system/
flop-pearl-scheduler -check-config -config /etc/flop-pearl-scheduler/config.yaml
systemctl daemon-reload && systemctl enable --now flop-pearl-scheduler
```

On a host without systemd, [`deploy/script/run.sh`](deploy/script/run.sh) does what the unit does. It restarts the scheduler and removes the Pearl container however the scheduler ended.

### Docker container

```bash
# config in /etc/flop-pearl-scheduler/config.yaml, with lock_file: /run/flop-pearl-scheduler/lock
VERSION=$(git describe --tags --always --dirty) \
  docker compose -f deploy/docker/docker-compose.yml up -d --build
```

The container runs with the host's network and PIDs, the Docker socket and `nvidia-smi` access, so it isolates nothing. We have tested it less than the binary; see [the differences](docs/deployment.md#way-3-container).

### Then

1. Start in `mode: dry_run` (the default) and check `curl -s 127.0.0.1:9469/readyz`.
2. Point the worker's `OPENAI_BASE_URL` at the scheduler's `listen` address and recreate the worker.
3. Set `mode: enabled`, restart, and check the Pearl miner's log for a hashrate.

From step 2 on the scheduler is in FLOP's inference path: [take it out](docs/deployment.md#taking-it-out) before stopping it.

## Documentation

| | |
| --- | --- |
| [docs/design.md](docs/design.md) | The rules it keeps, the state machine, kill against throttle, known limits |
| [docs/deployment.md](docs/deployment.md) | Prerequisites, rollout order, the three ways to run it, upgrading, removing |
| [docs/configuration.md](docs/configuration.md) | Every setting and flag |
| [docs/operations.md](docs/operations.md) | Endpoints, the kill switch, the log, `FAULT`, troubleshooting |
| [docs/metrics.md](docs/metrics.md) | Metrics, how to read them, queries, the Grafana dashboard |
| [docs/benchmarks.md](docs/benchmarks.md) | All measurements |

## Development

```bash
make test      # go vet and the tests, with the race detector
make build     # bin/flop-pearl-scheduler for this machine
make linux     # static linux/amd64 and linux/arm64 binaries with checksums
make docker    # the container image
make bench     # proxy overhead
```

The tests drive the state machine against a fake Pearl runtime and a fake clock, so they need no GPU and no Docker.

### Releasing

The version comes from the git tag: the build writes `git describe` into the binary, and `flop-pearl-scheduler -version` prints it. To release, tag a commit on `main` and push the tag:

```bash
git tag -a v0.2.0 -m v0.2.0
git push origin v0.2.0
```

The [release workflow](.github/workflows/release.yml) runs the tests, builds the Linux binaries and publishes a GitHub release with them, their checksums and the install script.

## Status and limits

We run this on a small number of miners. Read [the known limits](docs/design.md#known-limits) before relying on it, starting with these:

- Once the worker points at it, the scheduler is a single point of failure for FLOP's inference path.
- It depends on FLOP's internal worker and backend interfaces, checked against specific versions.
- `PEARL_MINING` means the miner container is on the GPU. Check the miner's own log to see that it hashes.
- Pearl earnings under frequent interruption are not established.

## License

[MIT](LICENSE)
