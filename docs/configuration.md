# Configuration

One YAML file, `/etc/flop-pearl-scheduler/config.yaml` by default (`-config <file>`). [`config.example.yaml`](../config.example.yaml) is a complete file. Unknown keys are an error. Check a file without starting anything:

```bash
flop-pearl-scheduler -check-config -config /etc/flop-pearl-scheduler/config.yaml
```

The file is read at start. Change it, then restart the scheduler. Two things can also be changed in the running scheduler: the kill switch (`pearl_enabled`), and, until the next restart, the throttle settings (`preemption` and the three `throttle_*` keys). See [operations.md](operations.md#endpoints).

## Top level

| Setting | Default | Meaning |
| --- | --- | --- |
| `mode` | `dry_run` | `dry_run` goes through the states and logs what it would do; `enabled` manages Pearl |
| `pearl_enabled` | `true` | Kill switch. `false` keeps the proxy up and Pearl off. Also `POST /admin/pearl?enabled=false` at run time. With a `state_file`, a switch-off made there outlasts a restart, whatever this key says, until `POST /admin/pearl?enabled=true` |
| `listen` | required | Address of the proxy, the one the worker's `OPENAI_BASE_URL` names. Use the gateway address of the worker's Docker network: the worker reaches it, the outside does not |
| `admin_listen` | `127.0.0.1:9469` | Metrics, health, kill switch, throttle settings. Whoever reaches it can switch Pearl off: keep it on loopback |
| `metrics_listen` | none | A second listener that serves `/metrics` and nothing else, for a scraper on another host |
| `lock_file` | `/run/flop-pearl-scheduler.lock` | One scheduler per GPU. Its directory is created if missing |
| `state_file` | `/var/lib/flop-pearl-scheduler/state.json` | Keeps a `FAULT` and a kill switch set at the admin endpoint across restarts. Its directory is created if missing. A file that cannot be written is logged and changes nothing else; one that cannot be read is a `FAULT`. `""` keeps nothing |
| `docker_socket` | `/var/run/docker.sock` | The Docker Engine socket |
| `gpu_uuid` | required | The GPU both miners use: `nvidia-smi --query-gpu=uuid --format=csv,noheader` |

## `flop`

| Setting | Default | Meaning |
| --- | --- | --- |
| `backend_container` | required | Name of the inference backend's container. The proxy forwards to this container's address, re-read every `fast_health_interval`, and its processes are the only ones allowed on the GPU next to Pearl |
| `backend_port` | `8000` | The backend's port inside its container |
| `inference_key_file` | required | File with the bearer for the backend's `/health` |
| `worker_diagnostics_url` | required | The worker's `/internal/session-diagnostics`: the liveness gate |
| `worker_info_url` | none | The worker's `/session/info`. Read for the metric `flop_worker_ready` only |
| `worker_token_file` | required | File with the bearer for the two worker URLs |
| `require_worker_alive` | `true` | `false` takes the worker out of the safety gates |
| `passthrough_get` | `[/health]` | GET paths forwarded without counting as GPU work |
| `min_free_vram_mib` | `600` | Free VRAM required before Pearl is started |
| `follow_backend_port` | `true` | The proxy listens only while the backend's own port accepts connections, checked twice a second. The worker takes its GPU measurement only when its backend address refuses a connection. `false` listens always: [design.md](design.md#gpu-work-the-proxy-does-not-see) |

Both secret files are read at every check, so a rotated secret is picked up without a restart.

## `pearl`

| Setting | Default | Meaning |
| --- | --- | --- |
| `image` | required | The miner image. Pin a version, better a digest. The scheduler never pulls: `docker pull` it beforehand |
| `container_name` | required | Name of the container the scheduler creates, kills and removes. It removes any container of that name |
| `pool`, `address`, `worker` | required | Passed to the miner as `--proxy`, `--address` and `--worker` |
| `extra_args` | `[]` | Appended to the miner's command line, for example a smaller workload shape |

## `scheduling`

| Setting | Default | Meaning |
| --- | --- | --- |
| `preemption` | `kill` | What a FLOP request does to a mining Pearl. `kill` removes it and starts it again after `idle_cooldown`. `throttle` freezes it in place and thaws it after `throttle_resume_after`. See [design.md](design.md#kill-or-throttle) |
| `idle_cooldown` | `120s` | FLOP idle time before Pearl is started |
| `preemption_timeout` | `2s` | Longest a FLOP request waits for Pearl to be frozen or gone. After that it is forwarded anyway |
| `release_deadline` | `15s` | A stop that takes longer is a `FAULT` |
| `cancel_hold` | `120s` | Busy time kept after a request that ended abnormally |
| `start_timeout` | `30s` | Longest a start may take to reach its CUDA context |
| `start_backoff` | `30s` | Pause after a failed start, doubled for each failure in a row |
| `max_start_attempts` | `3` | Failed starts in a row before `FAULT` |
| `fast_health_interval` | `2s` | Docker and `nvidia-smi`. Stale after five intervals |
| `slow_health_interval` | `15s` | Backend `/health` and worker liveness. Stale after four intervals |
| `gpu_sample_interval` | `1s` | GPU use per process, for the metrics only. `0` switches it off |
| `gpu_card_interval` | `5s` | Pause between readings of the whole card (2 s each: power and activity), for the metrics only. `0` switches it off |
| `gpu_process_interval` | `1s`, or `fast_health_interval` if that is shorter | How often the compute processes on the GPU are listed. One of neither container is GPU work that did not pass the proxy, and takes the GPU from Pearl. A value longer than `fast_health_interval` is an error; a list that fails for five of those stops Pearl |
| `foreign_work_hold` | `30s` | How long such work is taken to last after its process was found gone |
| `outside_work_pct` | `10` | GPU activity of the backend's own processes, in percent, that counts as work. Five samples in a row at or above it, with no request in the proxy since the sample before (2 s at least), mean the worker reaches the backend some other way: Pearl is stopped for `cancel_hold` after the last one. Needs `gpu_sample_interval`. `0` switches the check off |
| `throttle_period` | `5s` | Throttle: time from one thaw to the next while FLOP is busy. Leave it at 5 s: at 1.5 s and shorter the freeze fails every few minutes and Pearl is killed |
| `throttle_on` | `100ms` | Throttle: length of each thaw. `0` means no thaws: Pearl stays frozen for as long as FLOP is busy. Longer gives Pearl more hashrate and FLOP fewer tokens per second, in steps. Must be shorter than `throttle_period` |
| `throttle_resume_after` | `5s` | Throttle: FLOP idle time before Pearl is thawed for good and mines at its full rate again |

### The throttle settings

The three `throttle_*` settings apply with `preemption: throttle` only. While FLOP is busy Pearl is frozen, and a thaw lets it run for `throttle_on` once per `throttle_period`. With the defaults that is 100 ms every 5 s.

A thaw keeps the miner in touch with its pool and keeps a part of its hashrate, and it slows the FLOP turn it falls into. With a model that fills the GPU and `throttle_period: 5s` we measured:

| `throttle_on` | Pearl while FLOP is busy | FLOP |
| --- | --- | --- |
| `0` | no hashrate, no answer to the pool | the same tokens per second as without Pearl, after the first turn of a busy period |
| `100ms`, the default | 11% of its hashrate; follows the pool's tasks and submits shares | 12% fewer tokens per second; a long turn takes 14% longer |
| `1500ms` | 23% | 26% fewer; 36% longer |
| `2500ms` | 35% | 37% fewer; 59% longer |
| `4s` | 46% | 52% fewer; 110% longer |

The hashrate moves in these steps and not smoothly, and each point of it costs FLOP a little more than a point of its speed. Choose the share with `throttle_on` and leave `throttle_period` alone: a shorter period buys nothing more and makes the freeze fail. With a small model that leaves the GPU room, the thaw length made no difference and a turn was not slowed measurably. [design.md](design.md#tuning-the-thaws) explains why.

## Command line

| Flag | Meaning |
| --- | --- |
| `-config <file>` | The config file |
| `-check-config` | Load the file, report an error and exit. Touches nothing else |
| `-remove-pearl` | Remove the Pearl container named in the file and exit. For a supervisor to run after the scheduler has ended; never while one is running |
| `-version` | Print the version and exit |
