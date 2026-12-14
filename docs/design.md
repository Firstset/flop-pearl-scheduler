# Design

How the scheduler decides who has the GPU, and why it is built the way it is.

## Goal

A FLOP miner keeps a model loaded on its GPU and waits for sessions. Between sessions the GPU is idle. The scheduler mines Pearl in that idle time, on these terms:

- **FLOP always wins.** The worker, the backend, the loaded model and the public endpoint stay up. Nothing here may cost a FLOP session, a calibration or a penalty in exchange for Pearl revenue.
- **Pearl is best effort.** It runs only while that is known to be safe, and it is stopped first whenever that is in doubt.
- **Unattended.** It recovers by itself after a restart of the host or of any service, and it exposes metrics and logs.

Out of scope: unloading or restarting the FLOP model to make room for Pearl, changing anything about FLOP's protocol or accounting, and promising Pearl earnings.

## How it sees FLOP's GPU work

The FLOP worker reaches its inference backend through one HTTP endpoint, the worker's `OPENAI_BASE_URL`. A session turn is a `POST /v1/chat/completions` on it. The worker container itself has no GPU device, so everything FLOP does on the GPU goes through that endpoint.

The scheduler listens where `OPENAI_BASE_URL` points and forwards to the backend. It therefore sees every GPU request before the backend does, and can take the GPU away from Pearl before the request is forwarded. This is why it does not need to watch GPU utilization, which only shows work that has already started.

One process per GPU does three things:

- **Admission proxy.** `GET /health` passes straight through. Every other request counts as GPU work, so a path nobody listed stops Pearl instead of slipping past it.
- **Pearl lifecycle.** It creates, starts, freezes, kills and removes the Pearl miner container through the Docker socket: pinned image, the GPU by UUID, restart policy `no`.
- **Safety loop.** Every 2 seconds it reads Docker and `nvidia-smi`, every 15 seconds the backend's `/health` and the worker's liveness endpoint.

## Rules the scheduler keeps

1. It never stops, restarts or unloads the FLOP worker or backend.
2. Pearl is not on the GPU while a FLOP request that needs it is admitted or running.
3. A FLOP request is forwarded only after Pearl is confirmed gone, as long as that wait is short. If it cannot be confirmed in time, FLOP still goes first and Pearl stays off until an operator has looked.
4. Unknown is unsafe. If the state of FLOP, of Docker or of the GPU cannot be established, Pearl is stopped and not restarted.
5. Only the scheduler starts Pearl. The Pearl container has no Docker restart policy that could race it.
6. Pearl starts only with VRAM headroom to spare, and a Pearl failure never touches FLOP.
7. GPU utilization is never used to detect work.
8. A burst of requests is one preemption, and Pearl does not come back until every one of them is finished.

With `preemption: throttle`, rules 2 and 3 are weaker by design: Pearl stays on the GPU during a FLOP request, frozen except for one short slice per period, and a request is forwarded once Pearl is confirmed frozen rather than gone. Everything else holds, and anything other than a FLOP request that stops Pearl (rule 4, a fault, the kill switch, shutdown) still kills it.

## States

| State | Meaning | Pearl |
| --- | --- | --- |
| `UNKNOWN_SAFE_MODE` | Start-up, or health is bad or stale | stopped |
| `FLOP_BUSY` | A request is active, or the hold after an aborted one is running | stopped |
| `IDLE_COOLDOWN` | No FLOP work; waiting for the cooldown, or for a start backoff | stopped |
| `PEARL_STARTING` | Container started, waiting for its CUDA context | starting |
| `PEARL_MINING` | Pearl is on the GPU | running |
| `PEARL_THROTTLED` | Throttle mode only: a request is active, the hold after an aborted one is running, or FLOP has been idle for less than `throttle_resume_after` | frozen, thawed for `throttle_on` once per `throttle_period` |
| `PREEMPTING` | A stop is under way | being killed |
| `FAULT` | A stop could not be verified, or Pearl failed to start `max_start_attempts` times in a row | stop retried, never started |

Only an operator leaves `FAULT`: `POST /admin/clear-fault`.

## What happens on a FLOP request

1. The request is counted as active and Pearl starts are blocked.
2. If Pearl may be on the GPU, it is killed. The stop counts as verified when the container is not running and `nvidia-smi` lists no compute process other than the backend container's own.
3. The request is forwarded. Requests that arrive during the stop wait for the same stop.
4. When the last active request has finished, the cooldown starts. A request that ended abnormally (client gone, backend error) keeps FLOP busy for another `cancel_hold`, because the backend may still be generating.

In throttle mode step 2 is a freeze (`docker pause`, the cgroup freezer) and the request is forwarded when Docker confirms it. While FLOP is busy Pearl is thawed for `throttle_on` once per `throttle_period`. Step 4 has no cooldown: Pearl is thawed for good `throttle_resume_after` after the last request, or after the `cancel_hold`. A freeze that fails falls back to the kill. Only a Pearl in `PEARL_MINING` is throttled; one that is still starting is killed.

## Kill or throttle

`preemption` sets what a FLOP request does to a mining Pearl.

- **`kill`** (the default) removes the Pearl container. The request is forwarded when the container is gone and `nvidia-smi` shows that it has left the GPU. FLOP then has the whole GPU and all of its memory. Pearl comes back as a new process after FLOP has been idle for `idle_cooldown`, so every burst of FLOP work costs Pearl about two minutes of mining on top of the burst itself.
- **`throttle`** freezes the Pearl container (`docker pause`) and leaves it where it is. The process, its VRAM and its connection to the pool stay. The request is forwarded when Docker confirms the freeze. Pearl mines again `throttle_resume_after` after the last request, at once and in the same process. While FLOP is busy, the scheduler can let Pearl run for a moment at regular intervals: the [thaws](#what-a-thaw-is-for).

| | `kill` | `throttle` |
| --- | --- | --- |
| What a request waits for | Pearl killed and verified off the GPU: about 250 ms | Pearl frozen: 25 to 40 ms |
| Pearl during the request | not on the GPU | frozen, keeps its process and VRAM, one short thaw per period |
| Pearl after the request | restarted after `idle_cooldown` (120 s) | thawed after `throttle_resume_after` (5 s), same process |
| Cost to a FLOP turn | the wait only | the wait, plus the rounds Pearl had queued and what each thaw queues: nothing measurable with a small model, 5 to 15% with a model that fills the GPU and the default thaw |

Choose `kill` when Pearl must not be on the GPU at all during FLOP work, when the VRAM it holds is needed, or when `docker pause` does not work on the host. Choose `throttle` when FLOP work comes often: Pearl then loses seconds per burst instead of minutes.

The freeze is the cgroup freezer, applied from outside, so the miner needs no support for it and cannot ignore it. The Pearl Fortune miner has no intensity setting of its own. It survives long freezes. After a 90 s pause, beyond its own keepalive timeout, it took a new pool task within a millisecond of the thaw.

### What a thaw is for

In throttle mode a frozen Pearl does nothing: it does not hash, and it does not read or answer what its pool sends. A thaw lets it run for `throttle_on` once per `throttle_period` while FLOP is busy. That buys two things:

- **The miner stays in touch with its pool.** At each thaw it reads the pool's new tasks and submits what it has found. In ten minutes of continuous FLOP work with the default thaws it followed 17 task switches and had 2 shares accepted. Without thaws the pool hears nothing from the miner for the whole busy period. The pool we use kept the connection open through 10 min 46 s of that; a longer silence was not tried, and neither was what the miner does when a pool closes the connection.
- **Pearl keeps a part of its hashrate.** When the miner wakes it queues a batch of GPU work, three rounds on the cards we use, and the GPU finishes it after the process is frozen again. Each 100 ms thaw gave Pearl about half a second of GPU time. With the default settings that is 10 to 12% of the full hashrate. A thaw long enough for the batch to finish lets the miner queue another one.

The thaws are paid for by FLOP. The GPU work a thaw queues runs next to the FLOP turn. With a model that fills the GPU, each thaw made the turn 0.62 to 0.65 s longer. With a small model that leaves the GPU room, nothing was measurable.

### Tuning the thaws

Two settings shape the thaws. Both apply only while FLOP is busy, and both can be changed in the running scheduler: [operations.md](operations.md#changing-the-throttle-at-run-time).

What they buy is close to a straight exchange. With a model that fills the GPU, each percentage point of its hashrate that Pearl keeps costs FLOP about 1.15 points of its tokens per second, however the time is cut into periods and thaws. So the question is how much of FLOP's speed to give away, and then which settings give that away reliably.

**Keep `throttle_period` at 5 s and choose the share with `throttle_on`.** The miner queues its work in batches and queues the next one when the last has finished, so a longer thaw fits more batches. Measured with a model that fills the GPU, at a 5 s period:

| `throttle_on` | Batches per period | Pearl's hashrate while FLOP is busy | FLOP's tokens per second | A turn longer than the period takes |
| --- | --- | --- | --- | --- |
| `0` | none | 0 | 49.6, the same as without Pearl after the first turn of a busy period | the same |
| `100ms` to `1s`, the default | 1 | 11 to 12% | 43.5 | 14% longer |
| `1500ms` to `2s` | 2 | 23% | 36.5 | 36% longer |
| `2500ms` to `3500ms` | 3 | 34 to 35% | 31.2 | 59% longer |
| `4s` | 4 | 46% | 23.6 | 110% longer |

- **The hashrate moves in steps**, one per batch. Within a step a longer thaw changes nothing, for Pearl or for FLOP.
- **The speed FLOP loses is about linear in the hashrate Pearl keeps. The time a turn takes is not**: it is the inverse of the speed, so each step costs more time than the one before. Twice the hashrate of the default costs two and a half times its delay, four times the hashrate eight times.
- **A turn shorter than the thaw** is either untouched or about twice as long, depending on whether it falls into the thaw.
- **`0` means no thaws.** Pearl stays frozen from the first request of a busy period until `throttle_resume_after` after the last. FLOP gets the whole GPU: only the first turn of a busy period is slower, by 0.43 s in the median, while the GPU finishes what Pearl had queued. Pearl has no hashrate and gives its pool no answer for that time.

**Do not shorten `throttle_period` to get more hashrate.** A shorter period reaches the same hashrates at the same cost to FLOP, and no higher ones. It has two faults of its own:

- **The freeze fails.** At periods of 1.5 s and shorter a `docker pause` or `unpause` missed its deadline in 7 of 12 runs of about 3.5 minutes. The scheduler then kills Pearl, and Pearl is off for the rest of the busy period and the `idle_cooldown` after it. At 2 s and longer it did not happen.
- **The result is erratic.** With a 100 ms thaw, a period of 1.5 s gave 37% of the hashrate, and 1 s and 2 s both about 28%. It depends on how the period falls against the length of a batch.

A longer period than 5 s lowers the hashrate below the first step, with longer gaps in which the pool hears nothing from the miner. By the cost of one thaw, about 0.55 s of GPU time for Pearl and 0.63 s of a turn for FLOP, a 10 s period would leave Pearl about 5% and cost FLOP about 6%. This is an estimate.

With a small model that leaves the GPU room, the picture is different. A batch is finished long before the thaw ends, so the thaw length did not matter there: 300 ms gave the same hashrate as 100 ms, about 54% at a 1 s period, and no slowdown of the FLOP turn was measurable. Longer thaws at a 5 s period were not measured on such a miner.

`throttle_on` must be shorter than `throttle_period`.

How much the choice matters depends on how busy FLOP is, because Pearl mines at its full rate whenever FLOP is idle. On the miner in the [README's dashboard](../README.md#dashboard) FLOP had the GPU for 4.8% of the time. Raising Pearl from 11% to 46% of its hashrate during that time adds less than 2% to what it hashes over the whole period, and makes every FLOP turn twice as long. A client that waits a fixed time for a turn then gives up on turns it would have been served: we saw one give up after 60 s. On such a miner the default, or `throttle_on: 0`, is the better trade. A longer thaw earns its cost only where FLOP is busy for most of the time and a second of the GPU pays more from Pearl than from FLOP.

All figures, and the conditions they were measured under, are in [benchmarks.md](benchmarks.md#a-longer-thaw).

## Decisions

- **A request never waits longer than `preemption_timeout`** (2 s). If the stop is not verified by then, the request is forwarded anyway, the miss is counted, and an unverified stop ends in `FAULT`. Failing the FLOP turn instead would trade a FLOP loss for a Pearl problem.
- **Kill, not stop.** The Pearl Fortune miner ignores SIGTERM: `docker stop` waits out its grace period and ends in a kill anyway. There is no state to lose, because the miner keeps nothing on disk and the pool accepts a new connection right after a kill.
- **The worker gate is liveness, not readiness.** `GET /internal/session-diagnostics` answers from memory in about 1 ms. Anything but a 200 with the `flop.session-diagnostics.` schema counts as unknown, so a worker version that drops this internal endpoint stops Pearl instead of passing. The worker's `is_ready` in `/session/info` follows its connection to the chain RPC, can take 30 s to answer and says nothing about GPU work. When we used it as a gate it stopped Pearl about once a minute, so now it is only a metric.
- **Dry run** goes through the same states and logs what it would do, without touching Pearl.
- **One scheduler per GPU**, enforced with a lock file. A second instance stops at the lock, before it can reach a shutdown path that would remove the first one's Pearl container.
- **An independent watchdog removes Pearl when the scheduler dies.** The scheduler removes Pearl on a clean shutdown and at its next start, but not when it is killed outright. The systemd unit's `ExecStopPost`, or the run script, covers that.

## Known limits

- **The scheduler is in FLOP's inference path.** While it is down the worker cannot reach the backend and a turn fails. After a `kill -9` under systemd the proxy was back in 1.4 s. Take it out of the path before stopping it for longer: [deployment.md](deployment.md#taking-it-out).
- **A Pearl container started behind the scheduler's back is not noticed** until the scheduler's own next start replaces it. The same goes for any other GPU process that appears outside a preemption. Nothing but the scheduler should start GPU work on the card.
- **The VRAM gate looks at free memory before the start.** It cannot tell that the miner's workload will not fit once it has its CUDA context. A miner that is refused its workload retries for ever without hashing, and the scheduler still reports `PEARL_MINING`. After enabling, check the miner's own log for a hashrate.
- **A finished request can be counted as aborted** when the client closes the connection at the moment the response ends. It costs one `cancel_hold` of Pearl time.
- **Responses are assumed to end.** A request holds the GPU for FLOP until its response body is finished.
- **The interface it relies on is FLOP's internal one.** We checked the proxy position against the FLOP worker and backend versions in [benchmarks.md](benchmarks.md). If a later version sends GPU work some other way, the scheduler does not see it. After a FLOP upgrade, check that every request in the backend's log is also a `flop request` line in the scheduler's log.
- **Frequent thaws can cost Pearl a kill.** A freeze or thaw that misses its deadline falls back to the kill, and Pearl is off until FLOP has been idle for `idle_cooldown`. At a 5 s period it is rare: we saw it once in two days of normal operation. At periods of 1.5 s and shorter it happened every few minutes: [benchmarks.md](benchmarks.md#shorter-periods). The scheduler does not retry a slow freeze.
- **Pearl economics under interruption are not established.** We have not compared shares and payout under frequent kills or freezes with an uninterrupted run.
