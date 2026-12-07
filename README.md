# FLOP and Pearl Scheduler

Mine Pearl on the GPU of a FLOP miner while FLOP is idle, without putting FLOP at risk.

A FLOP miner keeps a model loaded on its GPU and waits for sessions. Between sessions the GPU does nothing. The scheduler gives that idle time to a Pearl miner and takes it back the moment FLOP has work: it sits between the FLOP worker and its inference backend, so it sees every GPU request before the backend does.

```
                        ┌──────────────────────────────┐
 FLOP worker ─ HTTP ──▶ │     flop-pearl-scheduler     │ ─ HTTP ──▶ FLOP backend (model on the GPU)
 (OPENAI_BASE_URL)      │  admission proxy + safety    │
                        └──────────────┬───────────────┘
                                       │ Docker: start, freeze, thaw, kill
                                       ▼
                                 Pearl miner container (same GPU)
```

- **FLOP always wins.** Before a FLOP request is forwarded, Pearl is frozen (`throttle`) or killed and verified off the GPU (`kill`). The scheduler never stops, restarts or unloads anything of FLOP's.
- **Unknown is unsafe.** If the state of FLOP, Docker or the GPU cannot be established, Pearl is stopped and not restarted.
- **Unattended.** A state machine with a dry-run mode, a kill switch, Prometheus metrics and a Grafana dashboard. It recovers by itself after a restart of the host or of any service.
- **Small.** One static Go binary of about 8 MB, one YAML file, no CUDA context of its own.

## Overhead

Measured on two FLOP miners (an RTX 5060 Ti with a small model, an RTX PRO 6000 Blackwell with Qwen3-14B filling the GPU) and with a local micro-benchmark. Details, conditions and what was not measured: [docs/benchmarks.md](docs/benchmarks.md).

| | `kill` | `throttle` |
| --- | --- | --- |
| Proxy hop, every request | about 0.06 ms | about 0.06 ms |
| Extra wait when Pearl is mining | 240 to 263 ms, once per burst | 23 to 42 ms, once per burst |
| Slowdown of the FLOP turn itself | none: Pearl is gone | none measurable with a small model; 5 to 15% with a model that fills the GPU |
| Pearl after the turn | restarted after a 120 s cooldown | full rate 5 s later, same process |
| Pearl during the turn | off | about 10% of its hashrate |

The scheduler itself uses no GPU. Its largest cost is optional: sampling GPU use per process once a second for the metrics takes about 12% of one CPU core, and can be slowed down or switched off.

`make bench` repeats the proxy micro-benchmark on your machine.

## Quick start

You need a Linux host with an NVIDIA GPU, Docker with the NVIDIA Container Toolkit, and a running FLOP miner (worker and backend containers). The full procedure, including the order that keeps FLOP safe during the rollout, is in [docs/deployment.md](docs/deployment.md).

### Binary with systemd

```bash
make linux                      # on any machine with Go 1.23+: dist/flop-pearl-scheduler-linux-amd64

# on the miner host, as root
install -m 0755 flop-pearl-scheduler-linux-amd64 /usr/local/bin/flop-pearl-scheduler
install -d /etc/flop-pearl-scheduler
install -m 0600 config.example.yaml /etc/flop-pearl-scheduler/config.yaml    # then edit it
install -m 0644 deploy/systemd/flop-pearl-scheduler.service /etc/systemd/system/
flop-pearl-scheduler -check-config -config /etc/flop-pearl-scheduler/config.yaml
systemctl daemon-reload && systemctl enable --now flop-pearl-scheduler
```

On a host without systemd, [`deploy/script/run.sh`](deploy/script/run.sh) does what the unit does: it restarts the scheduler and removes the Pearl container however the scheduler ended.

### Docker container

```bash
# config in /etc/flop-pearl-scheduler/config.yaml, with lock_file: /run/flop-pearl-scheduler/lock
docker compose -f deploy/docker/docker-compose.yml up -d --build
```

The container runs with the host's network and PIDs, the Docker socket and `nvidia-smi` access. It is packaging, not a sandbox, and it has been tested less than the binary: see [the differences](docs/deployment.md#way-3-container).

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

The tests drive the state machine against a fake Pearl runtime and a fake clock: no GPU or Docker needed.

## Status and limits

This is working software from a small number of miners, not a finished product. Read [the known limits](docs/design.md#known-limits) before relying on it. The ones that matter most:

- Once the worker points at it, the scheduler is a single point of failure for FLOP's inference path.
- It depends on FLOP's internal worker and backend interfaces, checked against specific versions.
- `PEARL_MINING` means the miner container is on the GPU, not that it hashes.
- Pearl earnings under frequent interruption are not established.
