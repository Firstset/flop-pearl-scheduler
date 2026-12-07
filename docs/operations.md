# Operations

## Endpoints

On `admin_listen` (`127.0.0.1:9469`):

| Endpoint | |
| --- | --- |
| `GET /readyz` | The state as JSON: state, active requests, whether Pearl is up or throttled, the kill switch, the fault, and the last health readings. 503 in `UNKNOWN_SAFE_MODE` and `FAULT` |
| `GET /healthz` | 200 while the process runs |
| `GET /metrics` | Prometheus text format: [metrics.md](metrics.md) |
| `POST /admin/pearl?enabled=true\|false` | The kill switch. `false` kills Pearl and keeps it off; the proxy stays up. Lasts until the next restart, which reads `pearl_enabled` from the config file again |
| `POST /admin/clear-fault` | Leave `FAULT` after looking at it |

`metrics_listen`, when set, serves `/metrics` and nothing else.

## Everyday commands

```bash
curl -s 127.0.0.1:9469/readyz | jq                            # state and health
curl -s -X POST '127.0.0.1:9469/admin/pearl?enabled=false'    # Pearl off, proxy stays
curl -s -X POST '127.0.0.1:9469/admin/pearl?enabled=true'
curl -s -X POST 127.0.0.1:9469/admin/clear-fault
docker logs --tail 20 pearl-miner                             # the hashrate
journalctl -u flop-pearl-scheduler -f                         # or the run script's log, or docker logs
```

## The log

JSON lines on standard output. The ones to know:

| `msg` | |
| --- | --- |
| `state` | Every state change, with `from`, `to` and `reason` |
| `flop request` | Every request that counted as GPU work: `code`, `pearl` (what it found on the GPU: `absent`, `throttled`, `preempted`), `admission_wait_ms`, `total_ms`, `aborted` |
| `Pearl frozen`, `Pearl thawed`, `Pearl off the GPU`, `Pearl mining` | Pearl's lifecycle, with the time each step took |
| `flop health`, `local telemetry` | A failing health gate, with the detail |
| `admission budget spent before Pearl was confirmed frozen or gone; forwarding` | A request waited the whole `preemption_timeout`. Look at what kept Pearl on the GPU |
| `Pearl release not verified` | The stop could not be verified within `release_deadline`: `FAULT` |

## FAULT

The scheduler is in `FAULT` when a stop of Pearl could not be verified, or when Pearl failed to start several times in a row. FLOP requests are still forwarded. Pearl is not started, and the stop is retried.

1. `curl -s 127.0.0.1:9469/readyz | jq .fault`
2. `pearl_release_not_verified`: look for what is on the GPU besides the backend, with `nvidia-smi --query-compute-apps=pid,name,used_memory --format=csv` and `docker ps -a`. A process that is neither the backend's nor Pearl's keeps every stop from being verified.
3. `pearl_start_failed`: `docker logs pearl-miner` if the container is still there, and the `Pearl start failed` lines in the scheduler's log. A missing image is the usual cause, because the scheduler does not pull.
4. When the cause is gone: `POST /admin/clear-fault`.

## Troubleshooting

| What you see | What it is |
| --- | --- |
| Exits at start with `backend address unknown at start` | The backend container is not running, or `flop.backend_container` is not its name. At boot this is normal until Docker has started the backend; the supervisor retries |
| Exits at start with `another scheduler holds the lock` | One is already running for this GPU. Never start a second one by hand in `enabled` mode; use `-check-config` to test a config file |
| Stays in `UNKNOWN_SAFE_MODE` | A health gate fails. `/readyz` shows which: `DockerOK`, `GPUOK`, `BackendOK`, `WorkerAlive`, and `Detail` has the error. `flop_worker_not_alive` with a 401 is the wrong token file |
| `PEARL_MINING`, but no hashrate in the miner's log and the GPU draws idle power | The miner did not get the VRAM for its workload and retries for ever. The gate `min_free_vram_mib` is checked before the start and cannot see this. Free more VRAM on the backend's side, or give the miner a smaller workload through `pearl.extra_args`; until then set `pearl_enabled: false` |
| `IDLE_COOLDOWN` for ever, log says `not starting Pearl: VRAM headroom` | Less than `min_free_vram_mib` is free next to the FLOP model |
| The worker's turns fail with connection refused | The scheduler is down and the worker points at it. Start it, or take it out of the path: [deployment.md](deployment.md#taking-it-out) |
| Pearl is killed about once a minute | A health gate flaps. Look at the `state` lines' `reason` |
| `nvidia-smi` shows 100% utilization on an idle card | A driver issue on Blackwell cards after a process on the GPU is killed. The scheduler does not use that figure: [metrics.md](metrics.md#how-to-read-them) |
| A request is logged with `aborted: true` and Pearl stays off or frozen for two minutes | The hold after a request that ended abnormally (`cancel_hold`): the backend may still be generating |
