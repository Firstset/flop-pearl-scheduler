# Deployment

You can run the scheduler on a FLOP miner host in three ways: as a binary under systemd, as a binary under the run script where there is no systemd, or as a container. The steps around them are the same.

For the first two ways, [the install script](#the-install-script) does the installation, steps 1 and 2 of the rollout, and later the upgrades.

We recommend the binary under systemd. The scheduler is in FLOP's inference path and controls Docker, so it gains nothing from being a container. The Docker socket is root on the host either way, and a host process survives a Docker restart.

## What the host needs

- Linux with an NVIDIA GPU, the NVIDIA driver and `nvidia-smi`.
- Docker with the NVIDIA Container Toolkit. The Pearl miner runs as a container with the GPU.
- A running FLOP miner: the worker and its inference backend as containers, the worker's session port reachable on the host.
- For `preemption: throttle`: `docker pause` has to work. It does on a normal host and in the nested Docker of the container-based rentals we tried.
- A Pearl address and a pool.
- Root. The scheduler uses the Docker socket and `nvidia-smi`.

Go 1.23 or later is needed only to build the binary yourself, which does not have to happen on the miner. The binaries of a release need no Go.

## Values to collect

```bash
# gpu_uuid
nvidia-smi --query-gpu=uuid --format=csv,noheader

# flop.backend_container, and the worker's container
docker ps --format '{{.Names}}\t{{.Image}}'

# listen: the gateway of the Docker network the worker is on, and a free port
docker inspect <worker-container> --format '{{range $name, $net := .NetworkSettings.Networks}}{{$name}} {{$net.Gateway}}{{end}}'

# What the worker uses today; you will need it to go back
docker exec <worker-container> printenv OPENAI_BASE_URL
```

You also need the files that hold the backend's inference API key and the worker's session auth token (`flop.inference_key_file`, `flop.worker_token_file`), and the worker's session port for `flop.worker_diagnostics_url`.

If the host firewall drops traffic from containers to the host, allow the worker's Docker network to reach the `listen` port.

## Order of the rollout

The order matters. While the worker still talks to the backend directly, the scheduler sees no FLOP work. Once the worker talks to the proxy, the scheduler has to be up.

1. **Install and start in `dry_run`.** Nothing touches Pearl or FLOP yet.
2. **Check it.** `curl -s 127.0.0.1:9469/readyz` should show `IDLE_COOLDOWN`, then `PEARL_MINING` with `"dry_run":true`, and `BackendOK` and `WorkerAlive` true. Probe the backend through the proxy: `curl -s -H "Authorization: Bearer $(cat <inference_key_file>)" http://<listen>/health`.
3. **Point the worker at the proxy.** Set the worker's `OPENAI_BASE_URL` to `http://<listen>/v1` and recreate the worker container. A recreate takes the worker away for a minute or two, so pick a moment without a session. From now on the scheduler is in FLOP's inference path.
4. **See a request go through.** Every FLOP turn is now a `flop request` line in the scheduler's log.
5. **Enable.** `docker pull` the Pearl image, set `mode: enabled`, restart the scheduler at a moment without a turn. Pearl starts after `idle_cooldown`.
6. **Check that Pearl hashes.** `docker logs --tail 20 pearl-miner` should show a hashrate. The state `PEARL_MINING` alone does not prove it; see [operations.md](operations.md#troubleshooting).

Enabling before step 3 would leave Pearl on the GPU during FLOP turns the scheduler cannot see.

## The install script

[`deploy/install.sh`](../deploy/install.sh) installs or upgrades the binary, the config file, and the systemd unit or, where there is no systemd, the run script. The releases after v0.1.0 include it. On the miner host, as root:

```bash
curl -fsSL https://github.com/Firstset/flop-pearl-scheduler/releases/latest/download/install.sh -o install.sh
bash install.sh --check                      # only the pre-checks; changes nothing
bash install.sh --pearl-address prl1...      # install and start in dry_run
```

What it does, in this order:

1. **Pre-checks.** The host: root, Linux, Docker, `nvidia-smi`, a GPU. Then the config file against the host: the new binary accepts it, `gpu_uuid` is a GPU of this host, the backend container runs, the two secret files are there, the worker answers, the `listen` address is on this host, the ports are free, and the Pearl image is there (a warning in `dry_run`, a failure in `enabled`). Before a restart it waits until FLOP has no request in flight, for up to `--wait-idle` seconds (120 by default).
2. **Backup.** Before a file is changed or the scheduler is restarted, the config file, the binary, the unit and the run script are copied to `/var/backups/flop-pearl-scheduler/<UTC time>/`, readable by root only. The script does not delete old backups.
3. **Install.** The release is downloaded and checked against its `SHA256SUMS`. An existing config file is never changed.
4. **Start**, or restart when the binary, the unit or the run script changed.
5. **Post-checks**, which are step 2 of the rollout: the service is up, `/readyz` reports a healthy state with `DockerOK`, `GPUOK`, `BackendOK` and `WorkerAlive` true, the backend's `/health` answers through the proxy, and the scheduler is still up a few seconds later.

What happens when a check fails:

| | |
| --- | --- |
| A pre-check fails on a host that has the scheduler | Nothing is changed. `--force` goes on |
| A pre-check fails on a new host | The files are installed, so that there is a config file to edit; the scheduler is not started. Fix the file or the host and run the script again |
| The post-checks fail after an upgrade | The binary, the unit and the run script of the backup are put back and the scheduler is restarted. `--no-rollback` keeps the new files |
| The post-checks fail after the first start | The scheduler is left running, in `dry_run`: it starts no Pearl while a health gate fails. `/readyz` and the log say which gate |

On a new host the script writes the config file from [`config.example.yaml`](../config.example.yaml), in `mode: dry_run`, with what it can read from the host:

| Setting | Where the value comes from | Option to set it |
| --- | --- | --- |
| `gpu_uuid` | The GPU, when the host has one | `--gpu-uuid` |
| `flop.backend_container` | The running container with `backend` in its name, when there is one | `--backend-container` |
| `listen` | The gateway of the backend container's Docker network, port 8001 | `--listen` |
| `pearl.worker` | The host name | `--pearl-worker` |
| `pearl.address` | | `--pearl-address` |

Everything else keeps the example's value, the paths of the two secret files included. When they are different on your host, the pre-checks say so: edit `/etc/flop-pearl-scheduler/config.yaml` and run the script again. Check `listen` in any case: it has to be an address the worker's container reaches.

The script never changes `mode`, never touches the worker or the backend, and never pulls the Pearl image. Steps 3 to 6 of the rollout stay yours. After an edit of the config file, such as `mode: enabled` in step 5, `bash install.sh --restart` restarts the scheduler with the same checks before and after.

Other options: `--version v0.2.0` installs that release instead of the latest; `--binary FILE` installs a binary you built, from a checkout of this repository; `--no-start` installs the files and starts nothing. `bash install.sh --help` lists them all.

To go back to a backup by hand, at a moment without a FLOP turn:

```bash
b=/var/backups/flop-pearl-scheduler/<UTC time>
install -m 0755 $b/flop-pearl-scheduler /usr/local/bin/flop-pearl-scheduler
install -m 0600 $b/config.yaml /etc/flop-pearl-scheduler/config.yaml
systemctl restart flop-pearl-scheduler
```

The script does not set up the container of way 3.

## Way 1: binary under systemd

Download `flop-pearl-scheduler-linux-amd64` (or `-arm64`) and `SHA256SUMS` from the [latest release](https://github.com/Firstset/flop-pearl-scheduler/releases/latest). Or build them on any machine with Go, or on the host:

```bash
make linux        # dist/flop-pearl-scheduler-linux-amd64, -arm64 and SHA256SUMS
```

On the host, as root, in a checkout of this repository:

```bash
sha256sum -c SHA256SUMS --ignore-missing
install -m 0755 flop-pearl-scheduler-linux-amd64 /usr/local/bin/flop-pearl-scheduler
install -d /etc/flop-pearl-scheduler
install -m 0600 config.example.yaml /etc/flop-pearl-scheduler/config.yaml   # then edit it
install -m 0644 deploy/systemd/flop-pearl-scheduler.service /etc/systemd/system/

flop-pearl-scheduler -check-config -config /etc/flop-pearl-scheduler/config.yaml
systemctl daemon-reload
systemctl enable --now flop-pearl-scheduler
journalctl -u flop-pearl-scheduler -f
```

With the repository and Go on the host, `make install` does the first four lines and keeps an existing config file.

What the unit adds to the binary:

- `Restart=always` with `RestartSec=1`: after a crash the proxy is back in about 1.4 s.
- `ExecStopPost` runs `flop-pearl-scheduler -remove-pearl`, so the Pearl container is removed however the process ended, a `kill -9` included.
- `StartLimitIntervalSec=0`: at boot the backend container may not be up yet. The scheduler exits when it cannot find the backend's address, and systemd retries for ever.
- `TimeoutStopSec=75`: a stop lets in-flight FLOP requests finish, for up to 60 s.

## Way 2: binary under the run script

For hosts without systemd, such as a GPU rental that is itself a container. Install the binary and the config as above, then run [`deploy/script/run.sh`](../deploy/script/run.sh) from whatever starts your services:

```bash
install -m 0755 deploy/script/run.sh /usr/local/bin/flop-pearl-scheduler-run
nohup setsid /usr/local/bin/flop-pearl-scheduler-run >> /var/log/flop-pearl-scheduler.log 2>&1 &
```

The script does what the unit does: it restarts the scheduler after `RESTART_DELAY` seconds (1 by default) and removes the Pearl container after every exit. `SIGTERM` to the script stops the scheduler cleanly and ends the loop. The binary and the config file come from `FLOP_PEARL_SCHEDULER_BIN` and `FLOP_PEARL_SCHEDULER_CONFIG`.

Without systemd, you have to start the script again after the host or the rental restarts, and rotate the log yourself.

## Way 3: container

```bash
VERSION=$(git describe --tags --always --dirty) \
  docker compose -f deploy/docker/docker-compose.yml up -d --build
docker logs -f flop-pearl-scheduler
```

[`deploy/docker/docker-compose.yml`](../deploy/docker/docker-compose.yml) expects the config file in `/etc/flop-pearl-scheduler/config.yaml` on the host. For the container, the file needs:

```yaml
lock_file: /run/flop-pearl-scheduler/lock
```

and the two secret files have to be mounted at the paths the config names; adjust the last volume in the Compose file.

What the container is given, and why:

| | Why |
| --- | --- |
| `network_mode: host` | The proxy listens on the address the worker calls, and reaches the backend container and the worker's port as the binary on the host would |
| `pid: host` | `nvidia-smi` lists GPU processes by host PID, and the scheduler matches them against `docker top` to tell the backend's processes from Pearl's. Without it the checks that Pearl has left the GPU, and that it has arrived, do not work |
| the Docker socket | To manage the Pearl container. This is root on the host, so the container isolates nothing |
| the GPU, capability `utility` | For `nvidia-smi`, which the NVIDIA Container Toolkit puts into the container. The scheduler opens no CUDA context and does not show up as a GPU process |
| `restart: always` | The restart after a crash |
| `stop_grace_period: 75s` | A stop lets in-flight FLOP requests finish |

Where it differs from the binary:

- **A container that is killed outright leaves Pearl running until it is back.** Inside the container the run script removes Pearl when the scheduler process ends by itself (a crash, an out-of-memory kill of the process), and a clean stop removes it too. `docker kill`, or anything else that takes the whole container down at once, does not; the scheduler removes the leftover Pearl when Docker has restarted it. Under systemd `ExecStopPost` closes this gap.
- **A restart of the Docker daemon takes the proxy down with the backend.**
- **We have tested it less.** We took the measurements in [benchmarks.md](benchmarks.md) with the binary, under systemd and under a run script. We have run the image end to end in `dry_run` against stub services, but not yet on a GPU host. Check that `/readyz` reports `GPUOK` true before you go past step 2 of the rollout.

## Taking it out

The scheduler is in FLOP's inference path once the worker points at it. To remove it, or before stopping it for more than a moment:

1. Set the worker's `OPENAI_BASE_URL` back to what it was (`http://backend:8000/v1` in a stock FLOP Compose file) and recreate the worker.
2. Only then stop and disable the scheduler: `systemctl disable --now flop-pearl-scheduler`, `SIGTERM` to the run script, or `docker compose down`.

To switch only Pearl off and keep the proxy: `pearl_enabled: false` and a restart, or `POST /admin/pearl?enabled=false`, which is kept across restarts until `POST /admin/pearl?enabled=true`.

## Upgrading

Run [the install script](#the-install-script) again: it backs up the installation, waits for a moment without a FLOP request, and puts the old version back when the new one fails its checks. Or by hand:

Replace the binary with the one from the new release (or rebuild the image) and restart at a moment without a FLOP turn. A restart lets in-flight requests finish, then the proxy refuses connections for about a second. Pearl is removed at the stop and starts again after `idle_cooldown`.

After upgrading the FLOP worker or backend, check that the scheduler still sees the GPU work: [design.md](design.md#known-limits).
