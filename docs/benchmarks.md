# Benchmarks

What the scheduler costs FLOP, what Pearl gets, and what the scheduler itself uses. Field figures are from two FLOP miners with the binary deployment; the proxy micro-benchmark can be repeated anywhere with `make bench`.

| | Miner A | Miner B |
| --- | --- | --- |
| GPU | RTX 5060 Ti, 16 GB | RTX PRO 6000 Blackwell, 96 GB |
| FLOP model | Qwen2.5-0.5B: barely loads the GPU | Qwen3-14B: fills the GPU |
| VRAM in use | FLOP 14,422 MiB, Pearl 326 MiB | FLOP 89,204 MiB, Pearl 964 MiB |
| Pearl Fortune miner v2.4.1, unthrottled | about 102 T/s at 140 W | about 460 T/s at 530 W |

These are the figures we saw on two machines, with few repetitions.

Miner B moved on 2026-12-09 to another machine with the same GPU model, a Workstation Edition card in place of a Server Edition one. There Pearl hashes at about 494 T/s at 600 W and a FLOP turn is about 7% faster. [Thaws or none](#thaws-or-none) was measured on the new machine, everything else for miner B on the old one.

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
| Miner B | not measured | 32 to 42 ms. On the new machine 26 to 67 ms in 47 of 55 freezes, and 82 ms to 1.4 s in the other 8 |
| A burst of 12 requests, miner A | one kill; each request waited 196 to 241 ms | one freeze; 11 of 12 waited 0 ms |
| Budget before the request is forwarded anyway | `preemption_timeout`, 2 s | the same |

## What Pearl costs a FLOP turn

| Turn | Without Pearl | Pearl killed for it | Pearl throttled |
| --- | --- | --- | --- |
| Miner A, 48 tokens | 0.95 s | 1.21 to 1.26 s | 0.91 s |
| Miner A, 512 tokens | 9.8 to 10.1 s | | 9.60 s |
| Miner B, 48 tokens | 1.07 s | | 1.56 s |
| Miner B, 512 tokens | 11.1 s | | 11.7 to 12.9 s |

- With the kill, the cost is the wait, about a quarter of a second per burst.
- With the throttle and a small model, nothing measurable.
- With the throttle and a model that fills the GPU, 5 to 15% of the turn: the GPU finishes the rounds Pearl had queued when it was frozen, and each thaw (100 ms every 5 s) queues more. `throttle_on: 0s` removes the thaws and leaves only the queued rounds at the start of a busy period: [measured below](#thaws-or-none).
- Paid FLOP sessions settled through the proxy in both modes, and in throttle mode with and without thaws, with the turn verified by the client.

## Thaws or none

`throttle_on` is the length of the thaw Pearl gets once per `throttle_period` while FLOP is busy. With `0` there is no thaw, and Pearl stays frozen from the first request of a busy period until `throttle_resume_after` after the last. This section compares the two on miner B, where the model fills the GPU: `throttle_on: 100ms` and `throttle_on: 0`, both with `throttle_period: 5s`, against Pearl switched off.

Measured on 2026-12-09 with scheduler `6bc89d8` and the FLOP backend v0.1.603. Every turn sent the same prompt with the same seed through the proxy, so each one generated the same tokens. The three settings were run in two rounds, the second in reverse order, and changed with `POST /admin/throttle` and the kill switch. Then FLOP was kept busy for ten minutes at each throttle setting, one 2,048-token turn after the other. 154 turns in all, none failed.

A turn inside a busy period, when Pearl is already frozen as the turn arrives:

| Turn | Pearl off | `throttle_on: 0` | `throttle_on: 100ms` |
| --- | --- | --- | --- |
| 48 tokens (12 each) | 0.98 to 0.99 s | 0.98 to 0.99 s | 0.98 to 0.99 s for 8, and 1.06 to 1.66 s for the 4 a thaw fell into |
| 512 tokens (8 each) | 10.27 to 10.29 s | 10.27 to 10.28 s | 11.2 to 12.3 s |
| 2,048 tokens (4, 19 and 17) | 41.30 s | 41.28 to 41.31 s | 46.5 to 48.1 s |
| Tokens per second on the long turns | 49.6 | 49.6 | 43.4 |

The first turn of a busy period, which meets a Pearl that mines at its full rate:

| Turn | `throttle_on: 0` | `throttle_on: 100ms` |
| --- | --- | --- |
| 48 tokens (12 each) | 1.02 to 1.65 s | 1.04 to 1.86 s |
| 512 tokens (8 and 7) | 10.43 to 10.90 s | 11.55 to 12.29 s |
| 2,048 tokens (4 and 3) | 41.36 to 41.68 s | 47.3 to 48.6 s |

- **With `0`, Pearl costs a busy period once.** The first turn took 0.03 to 0.67 s longer than without Pearl, 0.43 s in the median of 24. A small part of it is the freeze the request waits for. The rest is the GPU finishing the rounds Pearl had queued before it was frozen.
- **After that first turn there is no difference from a GPU without Pearl**, to within two hundredths of a second. This held for 15 turns in a row over ten minutes.
- **With `100ms`, every thaw costs the turn 0.62 to 0.65 s.** Pearl gets about 0.55 s of GPU time out of each 100 ms thaw: it queues its next rounds and the GPU runs them after the process is frozen again. A turn longer than the period is 14 to 15% slower, however long it is. A turn shorter than the period is either untouched or about 0.7 s slower.
- **The freeze is the same in both.** 47 of 55 took 26 to 67 ms. The other 8 took 82 ms to 1.4 s, two of them more than half a second, and the request waited that long.

What Pearl gets, from the two ten-minute busy periods:

| | `throttle_on: 0` | `throttle_on: 100ms` |
| --- | --- | --- |
| Hashrate while FLOP is busy | 0 | 50 to 60 T/s, 10 to 12% of the full 494 T/s |
| GPU time while FLOP is busy | none | 11% |
| The pool, while FLOP is busy | no answer from the miner for 10 min 46 s. The pool kept the connection open | 17 task switches followed, 2 shares accepted |
| At the thaw | 20 task switches that had queued up were read in 20 ms. One GPU handle was rebuilt and the miner hashed again about a second later | nothing to catch up on |
| First share accepted | 46 s after the thaw | 19 s after the thaw |
| Reported hashrate back at 494 T/s | 64 s after the thaw: it is a one-minute average | not seen: two requests of the miner's own worker froze Pearl again 43 s after the thaw |
| Miner restarts | none | none. One GPU handle rebuilt 13 s into the busy period, retried after 5 s |

So `throttle_on: 0` gives FLOP the whole GPU after the first half second of a busy period. The price is the tenth of its hashrate Pearl would keep while FLOP is busy, and its answers to the pool for that time. The pool tolerated a silence of almost eleven minutes. A longer one was not tried, and neither setting was followed to a payout.

The turns above went to the backend directly and no client verified them. A paid FLOP session with `throttle_on: 0` settled the same evening: one 512-token turn through the miner's public endpoint, with Pearl mining when it arrived. The request waited 43 ms for the freeze and took 10.9 s through the proxy, Pearl stayed frozen for all of it and was thawed 5.1 s later, and the client verified the turn.

Five requests of the miner's own worker arrived during the run, three of them while a benchmark turn was in progress. The backend serves one request at a time, so they waited behind that turn. The two throttled turns they overlapped are left out above.

## What FLOP costs Pearl

| | `kill` | `throttle` |
| --- | --- | --- |
| Pearl off the GPU per FLOP turn | about 2 minutes: the turn, then `idle_cooldown` (120 s), then the start | the turn plus `throttle_resume_after` (5 s) |
| Start to CUDA context | 0.7 to 1.0 s (miner A), 2.0 to 2.2 s (miner B) | not needed: same process |
| Start to first hashrate report | about 12 s | not needed |
| Hashrate while FLOP is busy | 0 | about 10 to 12% of full (100 ms thaw per 5 s); 0 with `throttle_on: 0s` |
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

- Calibration on the GPU. It would pass through the proxy and preempt Pearl like a turn, but we have not seen a backend do it.
- A stopped backend, a Docker daemon that does not answer, and a failing `nvidia-smi`. Only the unit tests cover these, because each would have meant disturbing a live FLOP miner.
- Pearl shares and payout under frequent kills or freezes, against an uninterrupted run.
- A Pearl frozen for longer than eleven minutes (`throttle_on: 0s` under a long busy period): whether the pool closes the connection, and what the miner does then.
