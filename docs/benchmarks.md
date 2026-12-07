# Benchmarks

What the scheduler costs FLOP, what Pearl gets, and what the scheduler itself uses. Field figures are from two FLOP miners with the binary deployment; the proxy micro-benchmark can be repeated anywhere with `make bench`.

| | Miner A | Miner B |
| --- | --- | --- |
| GPU | RTX 5060 Ti, 16 GB | RTX PRO 6000 Blackwell, 96 GB |
| FLOP model | Qwen2.5-0.5B: barely loads the GPU | Qwen3-14B: fills the GPU |
| VRAM in use | FLOP 14,422 MiB, Pearl 326 MiB | FLOP 89,204 MiB, Pearl 964 MiB |
| Pearl Fortune miner v2.4.1, unthrottled | about 102 T/s at 140 W | about 460 T/s at 530 W |

Treat the figures as what we saw on these two machines, with few repetitions. They are not guarantees.

## The proxy

Every FLOP request passes through the scheduler, whether or not Pearl is on the GPU.

| | Result |
| --- | --- |
| Micro-benchmark, loopback, 2 KiB request and 4 KiB response, no Pearl | 0.03 ms direct, 0.09 ms through the proxy: about 0.06 ms added per request (Linux, Go 1.23). On macOS with Go 1.27: 0.06 ms and 0.14 ms |
| Miner A, 48-token turn, no Pearl | 0.93 to 0.97 s through the proxy, 0.92 to 0.94 s direct |
| Miner B, 48-token and 512-token turns, no Pearl | 1.07 s and 11.1 s, direct and through the proxy alike |

The micro-benchmark is `BenchmarkProxy` against `BenchmarkDirect` in [`proxy_test.go`](../proxy_test.go): the same request to the same local backend, with and without the admission proxy in between. It measures the second HTTP hop, admission, metrics and the log line. On a real turn this disappears in the noise of the generation time.

## What a FLOP request waits for Pearl

The admission wait is the only time a request spends on Pearl's account before it is forwarded.

| | `kill` | `throttle` |
| --- | --- | --- |
| Miner A | 240 to 263 ms (6 preemptions) | 23 to 28 ms |
| Miner B | not measured | 32 to 42 ms |
| A burst of 12 requests, miner A | one kill; each request waited 196 to 241 ms | one freeze; 11 of 12 waited 0 ms |
| Budget before the request is forwarded anyway | `preemption_timeout`, 2 s | the same |

## What Pearl costs a FLOP turn

| Turn | Without Pearl | Pearl killed for it | Pearl throttled |
| --- | --- | --- | --- |
| Miner A, 48 tokens | 0.95 s | 1.21 to 1.26 s | 0.91 s |
| Miner A, 512 tokens | 9.8 to 10.1 s | | 9.60 s |
| Miner B, 48 tokens | 1.07 s | | 1.56 s |
| Miner B, 512 tokens | 11.1 s | | 11.7 to 12.9 s |

- With the kill, the cost is the wait: about a quarter of a second per burst.
- With the throttle and a small model, nothing measurable.
- With the throttle and a model that fills the GPU, 5 to 15% of the turn: the GPU finishes the rounds Pearl had queued when it was frozen, and each thaw (100 ms every 5 s) queues more. `throttle_on: 0s` removes the thaws and leaves only the queued rounds at the start of a busy period.
- Paid FLOP sessions settled through the proxy in both modes, with the turn verified by the client.

## What FLOP costs Pearl

| | `kill` | `throttle` |
| --- | --- | --- |
| Pearl off the GPU per FLOP turn | about 2 minutes: the turn, then `idle_cooldown` (120 s), then the start | the turn plus `throttle_resume_after` (5 s) |
| Start to CUDA context | 0.7 to 1.0 s (miner A), 2.0 to 2.2 s (miner B) | not needed: same process |
| Start to first hashrate report | about 12 s | not needed |
| Hashrate while FLOP is busy | 0 | about 10 to 12% of full (100 ms thaw per 5 s) |
| Back at full rate | after the restart | 5.2 s after the last request; the miner's own one-minute average takes a minute to show it |
| After a request that ended abnormally | off for another `cancel_hold` (120 s) | throttled for another `cancel_hold` |

The throttled hashrate follows the number of thaws, measured on miner A:

| Thawed / frozen | Hashrate | GPU power |
| --- | --- | --- |
| Unthrottled | 101.9 T/s | 139 W |
| 100 ms / 900 ms | about 55 T/s | 87 W |
| 300 ms / 700 ms | about 55 T/s | 87 W |
| 100 ms / 4.9 s | 9.6 to 11.1 T/s | 35 to 39 W |
| Frozen | 0 | 23 W |

In 30 minutes of continuous throttling at a 5 s period (360 cycles) the miner stayed healthy and followed 46 pool task switches, and was back at full rate within a minute of the last thaw. It logged two GPU faults in that time, both recovered by itself. Whether the hashrate a throttled miner reports turns into shares at that rate is not established.

## Failures

| | Result |
| --- | --- |
| Kill switch while Pearl mines | Off the GPU in 257 ms |
| `kill -9` of the scheduler while Pearl mines, systemd | `ExecStopPost` removed Pearl within 260 ms. The proxy refused connections for 1.4 s, most of it `RestartSec=1` |
| Restart with 12 requests in flight | All 12 finished before the process exited; the new process listened about 70 ms later |
| Worker not alive | Pearl stopped in 238 ms at the first failed check, started again by itself once the worker was back |
| A foreign process on the GPU when a request arrives | The request waited the full 2 s, was forwarded and answered; `FAULT` after 15 s, until an operator cleared it |
| Client gone mid-request | Logged as aborted, FLOP kept busy for `cancel_hold`; the next request was served normally |

## What the scheduler itself uses

| | |
| --- | --- |
| Binary | one static file of about 8 MB, one dependency (YAML) |
| GPU | none: it opens no CUDA context and holds no VRAM |
| Per-process GPU sampling (`gpu_sample_interval: 1s`) | one `nvidia-smi pmon` call a second, about 0.13 s and 0.12 s of CPU each: about 12% of one core. This is the largest cost; a longer interval or `0` lowers it |
| Whole-card sampling (`gpu_card_interval: 5s`) | one `nvidia-smi dmon` call of 2 s about every 7 s |
| Health checks | one `nvidia-smi` query and two Docker calls every 2 s, two HTTP requests every 15 s |

## Not measured

- A FLOP backend with calibration on the GPU: it would pass through the proxy and preempt Pearl like a turn, but we have not seen one.
- A stopped backend, a Docker daemon that does not answer, a failing `nvidia-smi`: covered by the unit tests only, because each would have meant disturbing a live FLOP miner.
- Pearl shares and payout under frequent kills or freezes, against an uninterrupted run.
