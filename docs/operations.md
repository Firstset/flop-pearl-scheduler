# Operations

## Endpoints

On `admin_listen` (`127.0.0.1:9469`):

| Endpoint | |
| --- | --- |
| `GET /readyz` | The state as JSON: state, active requests, whether Pearl is up or throttled, the kill switch and whether an operator set it (`pearl_off_by_operator`), the fault, why FLOP has the GPU (`gpu_busy`), the processes of neither container on the GPU (`gpu_processes`), and the last health readings. 503 in `UNKNOWN_SAFE_MODE` and `FAULT` |
| `GET /healthz` | 200 while the process runs |
| `GET /metrics` | Prometheus text format: [metrics.md](metrics.md) |
| `POST /admin/pearl?enabled=true\|false` | The kill switch. `false` kills Pearl and keeps it off; the proxy stays up. A switch-off is written to the `state_file` and outlasts a restart, whatever `pearl_enabled` in the config file says, until `enabled=true` is posted. `enabled=true` lasts until the next restart, which reads the config file again |
| `POST /admin/clear-fault` | Leave `FAULT` after looking at it. A restart does not leave it |
| `GET /admin/throttle` | The throttle settings in force, as JSON |
| `POST /admin/throttle?preemption=kill\|throttle&throttle_period=5s&throttle_on=100ms&throttle_resume_after=5s` | Change them without a restart: [below](#changing-the-throttle-at-run-time) |

`metrics_listen`, when set, serves `/metrics` and nothing else.

## Everyday commands

```bash
curl -s 127.0.0.1:9469/readyz | jq                            # state and health
curl -s -X POST '127.0.0.1:9469/admin/pearl?enabled=false'    # Pearl off, proxy stays
curl -s -X POST '127.0.0.1:9469/admin/pearl?enabled=true'
curl -s -X POST 127.0.0.1:9469/admin/clear-fault
curl -s 127.0.0.1:9469/admin/throttle | jq                    # throttle settings in force
curl -s -X POST '127.0.0.1:9469/admin/throttle?throttle_on=0' # Pearl frozen for as long as FLOP is busy
docker logs --tail 20 pearl-miner                             # the hashrate
journalctl -u flop-pearl-scheduler -f                         # or the run script's log, or docker logs
```

## Changing the throttle at run time

`POST /admin/throttle` changes `preemption`, `throttle_period`, `throttle_on` and `throttle_resume_after` in the running scheduler. The parameters have the names and the values of the config file's keys. Give the ones you want to change; the others keep their value.

```bash
curl -s -X POST '127.0.0.1:9469/admin/throttle?throttle_period=5s&throttle_on=250ms'  # a 250 ms thaw every 5 s
curl -s -X POST '127.0.0.1:9469/admin/throttle?throttle_on=0'                         # no thaw while FLOP is busy
curl -s -X POST '127.0.0.1:9469/admin/throttle?preemption=kill'                       # kill instead of freeze
```

- New timing holds from the next slice, also when Pearl is throttled at that moment.
- `preemption=throttle` holds from the next FLOP request that meets a mining Pearl.
- `preemption=kill` holds at once. A Pearl that is throttled under a FLOP request is killed within half a second and starts again after `idle_cooldown`.
- A change is checked like the config file and applied as a whole. A value that does not pass, or a parameter the endpoint does not know, is a 400 and changes nothing.

The change lasts until the next restart, which reads the config file again. The reply shows the settings in force and says so. To keep them, write the same values under `scheduling:` in the config file. Every change is logged as `throttling changed by operator`.

`mode` and everything else in the config file still need a restart.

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
| `GPU work outside the proxy: a compute process of neither container` | A process that is neither the backend's nor Pearl's is on the GPU, with its `pids`. FLOP's GPU measurement looks like this. Pearl is frozen without thaws, or killed, until `foreign_work_hold` after it has gone |
| `the backend is working and no request came through the proxy` | The worker reaches the backend some other way. Check its `OPENAI_BASE_URL` |
| `proxy listener closed`, `proxy listening` | The proxy followed the backend's own port: closed while the model is not loaded |
| `restored from the state file` | At start: a fault or an operator's switch-off from the run before is in force again |
| `state file not written` | A fault or switch-off will not outlast a restart. Once per cause; it is tried again every half second |

## FAULT

The scheduler is in `FAULT` when a stop of Pearl could not be verified, or when Pearl failed to start several times in a row. FLOP requests are still forwarded. Pearl is not started, and the stop is retried.

1. `curl -s 127.0.0.1:9469/readyz | jq .fault`
2. `pearl_release_not_verified`: look for what is on the GPU besides the backend, with `nvidia-smi --query-compute-apps=pid,name,used_memory --format=csv` and `docker ps -a`. A process that is neither the backend's nor Pearl's keeps every stop from being verified.
3. `pearl_start_failed`: `docker logs pearl-miner` if the container is still there, and the `Pearl start failed` lines in the scheduler's log. A missing image is the usual cause, because the scheduler does not pull.
4. `state_file_unreadable`: the `state_file` exists and could not be read or parsed, so whether the run before ended in a fault is unknown. Look at the file; clearing the fault writes a new one.
5. When the cause is gone: `POST /admin/clear-fault`. Restarting the scheduler does not clear a fault.

## Troubleshooting

| What you see | What it is |
| --- | --- |
| Exits at start with `backend address unknown at start` | The backend container is not running, or `flop.backend_container` is not its name. At boot this is normal until Docker has started the backend; the supervisor retries |
| Exits at start with `another scheduler holds the lock` | One is already running for this GPU. Never start a second one by hand in `enabled` mode; use `-check-config` to test a config file |
| Stays in `UNKNOWN_SAFE_MODE` | A health gate fails. `/readyz` shows which: `DockerOK`, `GPUOK`, `BackendOK`, `WorkerAlive`, and `Detail` has the error. `flop_worker_not_alive` with a 401 is the wrong token file |
| Stays in `UNKNOWN_SAFE_MODE` with `gpu_processes_unknown` | The list of compute processes fails: `nvidia-smi --query-compute-apps=pid`, or `docker top` of the two containers |
| `FLOP_BUSY` or `PEARL_THROTTLED` with no request, for a long time | `gpu_busy` in `/readyz` says why. `gpu_work_outside_proxy`: `gpu_processes` lists the PIDs; something other than the backend and Pearl is on the GPU. `backend_busy_outside_proxy`: the worker does not call the proxy. `gpu_renewal_draining`: the worker drains for a GPU measurement, for up to 30 minutes |
| Pearl stays off after a restart, `pearl_enabled: true` in the config file | `pearl_off_by_operator` in `/readyz`: it was switched off at the admin endpoint. `POST /admin/pearl?enabled=true` |
| The worker logs `GPU probe shadow entry skipped because backend may already be loaded` | Its backend address answered while the model was not loaded. Check `flop.follow_backend_port` and the `proxy listener closed` line |
| The worker cannot connect to the proxy (`ECONNREFUSED`) | The backend's own port is closed: the proxy follows it. Look at the backend |
| `PEARL_MINING`, but no hashrate in the miner's log and the GPU draws idle power | The miner did not get the VRAM for its workload and retries for ever. The gate `min_free_vram_mib` is checked before the start and cannot see this. Free more VRAM on the backend's side, or give the miner a smaller workload through `pearl.extra_args`; until then set `pearl_enabled: false` |
| `IDLE_COOLDOWN` for ever, log says `not starting Pearl: VRAM headroom` | Less than `min_free_vram_mib` is free next to the FLOP model |
| The worker's turns fail with connection refused | The scheduler is down and the worker points at it. Start it, or take it out of the path: [deployment.md](deployment.md#taking-it-out) |
| Pearl is killed about once a minute | A health gate flaps. Look at the `state` lines' `reason` |
| `nvidia-smi` shows 100% utilization on an idle card | A driver issue on Blackwell cards after a process on the GPU is killed. The scheduler does not use that figure: [metrics.md](metrics.md#how-to-read-them) |
| A request is logged with `aborted: true` and Pearl stays off or frozen for two minutes | The hold after a request that ended abnormally (`cancel_hold`): the backend may still be generating |
