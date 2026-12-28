# Metrics

`GET /metrics` on `admin_listen`, and on `metrics_listen` when set, in the Prometheus text format. Every name carries the prefix `flop_pearl_`.

A FLOP turn is often shorter than a scrape interval, so a gauge read at scrape time misses most turns. The series that say how the GPU is shared are therefore counters of seconds, added up inside the scheduler, and `rate()` over one is the exact share of any window.

## State and requests

| Metric | Meaning |
| --- | --- |
| `scheduler_state{state}` | 1 for the current state, 0 for the others |
| `scheduler_state_seconds_total{state}` | Time spent in each state, booked at every state change. The eight series add up to the wall clock |
| `flop_active_jobs` | FLOP requests in flight |
| `flop_busy_seconds_total` | Time with at least one FLOP request in flight. Less than the FLOP states' time by the hold after an aborted request and the time it takes to stop Pearl |
| `flop_requests_total{path,code}` | Requests that counted as GPU work |
| `flop_request_duration_seconds{pearl}` | Histogram, by what the request found on the GPU: `absent`, `throttled` or `preempted` |
| `admission_wait_seconds` | Histogram: how long a request waited for Pearl to be frozen or gone |
| `aborted_requests_total`, `proxy_errors_total` | Requests that ended abnormally, and requests the backend could not be reached for |
| `preemption_timeout_total` | Requests forwarded before Pearl was confirmed frozen or gone |
| `gpu_work_outside_proxy_total{reason}` | Times GPU work that is not a request took the GPU from Pearl: `gpu_work_outside_proxy` (a compute process of neither container, such as FLOP's GPU measurement), `backend_busy_outside_proxy` (the worker does not call the proxy) |
| `scheduler_fail_closed_total{reason}` | Times the scheduler stopped Pearl because safety could not be established, and faults |

## Health

| Metric | Meaning |
| --- | --- |
| `flop_backend_ready`, `flop_worker_alive` | The two FLOP gates |
| `flop_worker_ready`, `flop_worker_ready_check_errors_total` | The worker's own readiness, when `flop.worker_info_url` is set. Not a gate |
| `pearl_running` | The Pearl container is running (a frozen one counts) |
| `gpu_memory_used_bytes` | The whole card |
| `gpu_foreign_processes` | Compute processes on the GPU that are neither the backend's nor Pearl's. 0 except during a GPU measurement |
| `gpu_process_list_errors_total` | Failed lists of the GPU's compute processes. Five `fast_health_interval`s without a good one stop Pearl |
| `proxy_listening` | The proxy's listener is open: it follows the backend's own port |
| `flop_gpu_renewal_due`, `flop_gpu_renewal_draining`, `flop_gpu_renewal_postponements` | The worker's `gpuRenewal` from its diagnostics answer. While it drains, Pearl is off or throttled. All 0 for a worker that does not report it |

## Pearl

| Metric | Meaning |
| --- | --- |
| `pearl_start_total{result}` | `ok`, `failed`, `no_vram_headroom`, `dry_run` |
| `pearl_start_to_cuda_seconds` | Histogram: start to CUDA context |
| `pearl_stop_total{reason}` | Kills, by reason: `flop_work`, `kill_switch`, `preemption_kill` (a switch to `kill` at run time), `shutdown`, `reconcile`, a health reason, ... |
| `pearl_preemption_duration_seconds` | Histogram: kill to verified off the GPU |
| `pearl_exit_total` | Times the container ended by itself |
| `pearl_throttle_total`, `pearl_freeze_duration_seconds` | Throttle mode: freezes, and how long each took |
| `pearl_throttle_slices_total` | Throttle mode: thaws while FLOP was busy |
| `pearl_resume_total` | Throttle mode: final thaws |
| `pearl_throttle_fallback_kill_total{step}` | Throttle mode: a freeze or thaw failed and Pearl was killed instead |

## GPU sharing

| Metric | Meaning |
| --- | --- |
| `gpu_process_busy_seconds_total{process}` | SM utilization per owner, integrated over time: `flop` is the backend container, `pearl` the Pearl container, `other` anything else (should stay 0) |
| `gpu_process_utilization_percent{process}`, `gpu_process_memory_bytes{process}` | The last sample of the same, and the framebuffer memory |
| `gpu_active_seconds_total`, `gpu_active_percent` | Share of time the whole card's compute engine was active, integrated and last sample. From the hardware performance counters, not from `utilization.gpu`. Absent on a card older than Hopper, which has no such counter |
| `gpu_energy_joules_total`, `gpu_power_watts` | Power draw, integrated and last sample |
| `gpu_samples_total{source}`, `gpu_sample_errors_total{source}` | Samples taken by `pmon` and by `dmon`, and samples dropped because `pmon`, `dmon` or Docker failed |

The GPU figures come from two loops. `nvidia-smi pmon -c 1 -s um` gives the use per process and runs every `scheduling.gpu_sample_interval`. `nvidia-smi dmon -c 3 -s p --gpm-metrics 1` gives the power and the engine activity; a call takes about 2 s because the counter needs two readings, and `scheduling.gpu_card_interval` is the pause between two calls. Processes are matched to the two containers by PID, through `docker top`.

The sampling feeds the metrics and one check, the backend that works while the proxy has no request (`scheduling.outside_work_pct`). A failing `nvidia-smi` drops samples and cannot stop Pearl. After a gap one per-process sample stands for 5 s at most, and one reading of the card for 21 s. What the sampling costs is in [benchmarks.md](benchmarks.md#what-the-scheduler-itself-uses).

## How to read them

- **Who has the GPU** is the state time: FLOP in `FLOP_BUSY`, `PREEMPTING` and `PEARL_THROTTLED`, Pearl in `PEARL_MINING`, nobody in the rest. It is exact, but it says who was allowed on the GPU, not how hard the GPU worked.
- **For a single turn, read the scheduler's own counters** (`flop_busy_seconds_total`, the state seconds, the request histogram). They match the log to the millisecond. The per-process figures are samples, one a second, and are right over many turns.
- **The whole card's activity is the hardware counter, not `utilization.gpu`.** On Blackwell cards the classic figure can stay at 100% after a process on the GPU ends abnormally (NVIDIA bug 5446845, [forum thread](https://forums.developer.nvidia.com/t/bug-rtx-5090-gpus-remain-at-100-sm-with-no-process-after-pytorch-ddp-sigterm/381452)), and the scheduler ends Pearl with SIGKILL. We measured it on an RTX PRO 6000 Blackwell with only the idle FLOP model loaded: `utilization.gpu` 100%, the hardware counters 0.0, the card at about 100 W against 535 W when Pearl mines. So `gpu_active_*` is the GPM graphics activity (`gract` in `dmon`).
- **SM% is the share of time a process had a kernel running on the GPU**, not the compute it got. During a FLOP turn with Pearl frozen, the rounds Pearl had queued still show for a moment, and the two owners can add up to more than 100%.
- **Hashrate and shares are not here.** The scheduler does not read the miner's log.

## Useful queries

```promql
# Share of the last hour FLOP had the GPU
sum(increase(flop_pearl_scheduler_state_seconds_total{state=~"FLOP_BUSY|PREEMPTING|PEARL_THROTTLED"}[1h])) / 3600

# Share of the last hour Pearl mined unthrottled
increase(flop_pearl_scheduler_state_seconds_total{state="PEARL_MINING"}[1h]) / 3600

# Median wait a FLOP request paid for Pearl
histogram_quantile(0.5, sum by (le) (rate(flop_pearl_admission_wait_seconds_bucket[1h])))

# Worth an alert
flop_pearl_scheduler_state{state="FAULT"} == 1
increase(flop_pearl_preemption_timeout_total[1h]) > 0
```

## Dashboard

[`dashboards/flop-pearl-gpu-sharing.json`](../dashboards/flop-pearl-gpu-sharing.json) is a Grafana dashboard over these series: who has the GPU, how hard the GPU works, and what Pearl costs FLOP. Import it (Dashboards → New → Import) and choose the Prometheus-compatible datasource. It selects a miner by the `instance` label of the scrape.
