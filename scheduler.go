package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// State is one node of the per-GPU state machine (docs/design.md).
type State string

const (
	StateUnknown  State = "UNKNOWN_SAFE_MODE"
	StateBusy     State = "FLOP_BUSY"
	StateCooldown State = "IDLE_COOLDOWN"
	StateStarting State = "PEARL_STARTING"
	StateMining   State = "PEARL_MINING"
	StatePreempt  State = "PREEMPTING"
	// StateThrottled: FLOP is busy and Pearl is kept, frozen, on the GPU. It is thawed for a
	// short slice once per period, so it keeps mining at a fraction of its hashrate.
	StateThrottled State = "PEARL_THROTTLED"
	StateFault     State = "FAULT"
)

// What a FLOP request found on the GPU when it was admitted: the label of its duration.
const (
	PearlAbsent    = "absent"    // no Pearl container
	PearlThrottled = "throttled" // Pearl kept on the GPU, frozen, with a thaw per period
	PearlPreempted = "preempted" // Pearl killed for this request, or being killed
)

var allStates = []State{StateUnknown, StateBusy, StateCooldown, StateStarting, StateMining, StateThrottled, StatePreempt, StateFault}

// PearlRuntime is the Pearl container's lifecycle, as the scheduler needs it.
type PearlRuntime interface {
	Start(ctx context.Context) error           // create and start; the image must be present
	Kill(ctx context.Context) error            // SIGKILL; nil when already stopped or absent
	Running(ctx context.Context) (bool, error) // false when absent; a frozen container is running
	Pause(ctx context.Context) error           // freeze every process; nil when already frozen
	Unpause(ctx context.Context) error         // thaw; nil when not frozen
	Remove(ctx context.Context) error
}

// GPUView is what the scheduler can see of the GPU.
type GPUView interface {
	// ForeignPIDs are compute processes on the GPU that do not belong to FLOP's backend.
	ForeignPIDs(ctx context.Context) ([]int, error)
}

// FastHealth is refreshed every couple of seconds from local sources.
type FastHealth struct {
	At           time.Time
	DockerOK     bool
	GPUOK        bool
	PearlRunning bool
	FreeMiB      int
}

// SlowHealth is FLOP's own view: backend health and worker liveness. The worker's readiness
// (is_ready) is deliberately not here: it follows the worker's chain connection, which says
// nothing about GPU work, and its endpoint takes up to 30 s to answer on a slow RPC.
type SlowHealth struct {
	At          time.Time
	BackendOK   bool
	WorkerAlive bool
	Detail      string
}

type Settings struct {
	DryRun             bool
	IdleCooldown       time.Duration
	PreemptionTimeout  time.Duration // how long an admitted request waits for Pearl to be gone
	ReleaseDeadline    time.Duration // how long a preemption may take before it is a fault
	CancelHold         time.Duration // busy time kept after a request that ended abnormally
	StartTimeout       time.Duration // start to CUDA context
	StartBackoff       time.Duration
	MaxStartAttempts   int
	FastStaleAfter     time.Duration
	SlowStaleAfter     time.Duration
	RequireWorkerAlive bool
	MinFreeMiB         int

	// Throttle replaces the kill on a FLOP request with a freeze. Everything else that stops
	// Pearl (unknown health, a fault, the kill switch, shutdown) still kills it.
	Throttle            bool
	ThrottlePeriod      time.Duration // one thaw per period while FLOP is busy
	ThrottleOn          time.Duration // length of the thaw; 0 keeps Pearl frozen throughout
	ThrottleResumeAfter time.Duration // FLOP idle time before Pearl is thawed for good
}

// Throttling is the part of the settings an operator can change while the scheduler runs.
type Throttling struct {
	Throttle    bool // false: a FLOP request kills Pearl
	Period      time.Duration
	On          time.Duration
	ResumeAfter time.Duration
}

func (t Throttling) validate() error {
	if t.On < 0 || t.Period <= t.On || t.ResumeAfter < 0 {
		return errors.New("throttle_period must be longer than throttle_on, and neither may be negative")
	}
	return nil
}

type preemptOp struct{ done chan struct{} }

// throttleOp is one stretch of throttling, from the first freeze to the final thaw or a kill.
type throttleOp struct {
	frozen chan struct{} // closed once the first freeze is confirmed, or a fallback kill is done
	stop   chan struct{} // closed when the stretch ends
}

type Scheduler struct {
	// cfg is fixed after NewScheduler, except for the four throttle fields: those change in
	// UpdateThrottling and are read with mu held.
	cfg   Settings
	pearl PearlRuntime
	gpu   GPUView
	log   *slog.Logger
	m     *Metrics
	now   func() time.Time

	lifecycle sync.Mutex // serializes Pearl start and kill

	mu            sync.Mutex
	state         State
	enabled       bool // operator kill switch
	active        int
	holdUntil     time.Time
	idleSince     time.Time
	pearlUp       bool // a Pearl container may exist: set before start, cleared after a verified stop
	dryMining     bool
	fault         string
	startFailures int
	nextStartAt   time.Time
	preempt       *preemptOp
	throttle      *throttleOp   // non-nil while Pearl is throttled
	resuming      bool          // the final thaw is under way
	throttleIdle  time.Time     // since when FLOP has been idle during a throttle
	retune        chan struct{} // closed, and replaced, when the throttle settings change
	fast          FastHealth
	slow          SlowHealth
	startedAt     time.Time
	accountedAt   time.Time // up to when state and busy time have been added to the counters
}

func NewScheduler(cfg Settings, pearl PearlRuntime, gpu GPUView, log *slog.Logger, m *Metrics) *Scheduler {
	o := &Scheduler{cfg: cfg, pearl: pearl, gpu: gpu, log: log, m: m, now: time.Now, state: StateUnknown, enabled: true, retune: make(chan struct{})}
	// Until the first reconciliation proves otherwise, assume a Pearl container is there.
	o.pearlUp = !cfg.DryRun
	m.SetState(StateUnknown)
	for _, s := range allStates {
		m.Add("scheduler_state_seconds_total", 0, "state", string(s))
	}
	m.Add("flop_busy_seconds_total", 0)
	return o
}

// account adds the time since the last call to the counter of the current state, and to
// FLOP's busy time while a request is in flight. It is called before anything changes the
// state or the number of requests, and on every tick, so the counters are exact at a change
// and at most one tick behind otherwise. A gauge sampled at scrape time cannot say how long a
// state lasted: a FLOP turn is shorter than a scrape interval. Caller holds mu.
func (o *Scheduler) account() {
	now := o.now()
	if d := now.Sub(o.accountedAt).Seconds(); !o.accountedAt.IsZero() && d > 0 {
		o.m.Add("scheduler_state_seconds_total", d, "state", string(o.state))
		if o.active > 0 {
			o.m.Add("flop_busy_seconds_total", d)
		}
	}
	o.accountedAt = now
}

func (o *Scheduler) setState(s State, reason string) {
	if o.state == s {
		return
	}
	o.log.Info("state", "from", o.state, "to", s, "reason", reason, "active", o.active)
	o.account()
	o.state = s
	o.m.SetState(s)
}

func (o *Scheduler) SetFast(h FastHealth) { o.mu.Lock(); o.fast = h; o.mu.Unlock() }
func (o *Scheduler) SetSlow(h SlowHealth) { o.mu.Lock(); o.slow = h; o.mu.Unlock() }

func (o *Scheduler) SetEnabled(v bool) {
	o.mu.Lock()
	o.enabled = v
	o.mu.Unlock()
	o.log.Info("kill switch", "pearl_enabled", v)
}

// throttling is the throttle settings in force. Caller holds mu.
func (o *Scheduler) throttling() Throttling {
	return Throttling{o.cfg.Throttle, o.cfg.ThrottlePeriod, o.cfg.ThrottleOn, o.cfg.ThrottleResumeAfter}
}

func (o *Scheduler) Throttling() Throttling {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.throttling()
}

// UpdateThrottling lets an operator change the throttle settings without a restart. change
// gets the settings in force; the result is validated and applied as a whole, or not at all.
// New timing holds from the next slice, also in a stretch of throttling that is under way.
// A switch to throttle holds from the next FLOP request that meets a mining Pearl. A switch
// to kill holds at once: a Pearl that is throttled under FLOP work is killed at the next tick.
func (o *Scheduler) UpdateThrottling(change func(*Throttling) error) (Throttling, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	old := o.throttling()
	t := old
	if err := change(&t); err != nil {
		return old, err
	}
	if err := t.validate(); err != nil {
		return old, err
	}
	if t == old {
		return old, nil
	}
	o.cfg.Throttle, o.cfg.ThrottlePeriod, o.cfg.ThrottleOn, o.cfg.ThrottleResumeAfter = t.Throttle, t.Period, t.On, t.ResumeAfter
	close(o.retune) // wakes the slice loop, which may be waiting out a long period
	o.retune = make(chan struct{})
	o.log.Info("throttling changed by operator", "throttle", t.Throttle, "period", t.Period.String(), "on", t.On.String(), "resume_after", t.ResumeAfter.String())
	return t, nil
}

// ClearFault lets an operator leave FAULT after looking at it.
func (o *Scheduler) ClearFault() {
	o.mu.Lock()
	o.fault, o.startFailures = "", 0
	o.mu.Unlock()
	o.log.Info("fault cleared by operator")
}

type Snapshot struct {
	State     State      `json:"state"`
	Active    int        `json:"active_requests"`
	PearlUp   bool       `json:"pearl_up"`
	Throttled bool       `json:"pearl_throttled"`
	Enabled   bool       `json:"pearl_enabled"`
	DryRun    bool       `json:"dry_run"`
	Fault     string     `json:"fault,omitempty"`
	Fast      FastHealth `json:"fast_health"`
	Slow      SlowHealth `json:"slow_health"`
}

func (o *Scheduler) Snapshot() Snapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return Snapshot{o.state, o.active, o.pearlUp || o.dryMining, o.throttle != nil, o.enabled, o.cfg.DryRun, o.fault, o.fast, o.slow}
}

// unsafeReason reports why FLOP safety cannot be established. Caller holds mu.
func (o *Scheduler) unsafeReason(now time.Time) string {
	switch {
	case o.fast.At.IsZero() || now.Sub(o.fast.At) > o.cfg.FastStaleAfter:
		return "local_telemetry_stale"
	case !o.fast.DockerOK:
		return "docker_api"
	case !o.fast.GPUOK:
		return "gpu_telemetry"
	case o.slow.At.IsZero() || now.Sub(o.slow.At) > o.cfg.SlowStaleAfter:
		return "flop_health_stale"
	case !o.slow.BackendOK:
		return "flop_backend_unhealthy"
	case o.cfg.RequireWorkerAlive && !o.slow.WorkerAlive:
		return "flop_worker_not_alive"
	}
	return ""
}

// beginPreempt starts one preemption unless one is running. Caller holds mu.
func (o *Scheduler) beginPreempt(reason string) *preemptOp {
	if o.preempt == nil {
		o.preempt = &preemptOp{done: make(chan struct{})}
		go o.runPreempt(o.preempt, reason)
	}
	return o.preempt
}

// Admit is called before a FLOP GPU request is forwarded. It marks FLOP busy, gets Pearl off
// the GPU, and returns once that is verified or the admission budget is spent. The returned
// function must be called when the request, including its response body, is finished.
// pearl says what the request met: PearlThrottled, PearlPreempted or PearlAbsent.
func (o *Scheduler) Admit(ctx context.Context) (release func(aborted bool), waited time.Duration, pearl string) {
	start := o.now()
	o.mu.Lock()
	o.account()
	o.active++
	o.m.SetActive(o.active)
	pearl = PearlAbsent
	var wait <-chan struct{}
	switch {
	case o.cfg.Throttle && o.throttle != nil && o.preempt == nil:
		// Already throttled: a later request of the same burst waits for the same freeze.
		// If the final thaw is under way, it is too late for that: freeze again.
		if o.resuming {
			o.endThrottle()
			o.beginThrottle()
		}
		wait = o.throttle.frozen
		pearl = PearlThrottled
	case o.cfg.Throttle && o.pearlUp && o.state == StateMining && o.fault == "" && o.preempt == nil && !o.resuming:
		wait = o.beginThrottle().frozen
		pearl = PearlThrottled
		o.setState(StateThrottled, "flop_work")
	case o.pearlUp:
		wait = o.beginPreempt("flop_work").done
		pearl = PearlPreempted
		if o.fault == "" {
			o.setState(StatePreempt, "flop_work")
		}
	case o.dryMining:
		o.dryMining = false
		o.m.Inc("pearl_stop_total", "reason", "flop_work_dry_run")
		o.log.Info("dry run: would preempt Pearl", "reason", "flop_work")
		o.setState(StateBusy, "flop_work")
	case o.state == StateCooldown || o.state == StateStarting || o.state == StateMining:
		o.setState(StateBusy, "flop_work")
	}
	o.mu.Unlock()

	if wait != nil {
		timer := time.NewTimer(o.cfg.PreemptionTimeout)
		select {
		case <-wait:
		case <-timer.C:
			// FLOP comes first: the request is forwarded anyway and the miss is counted.
			o.m.Inc("preemption_timeout_total")
			o.log.Error("admission budget spent before Pearl was confirmed frozen or gone; forwarding", "budget", o.cfg.PreemptionTimeout.String())
		case <-ctx.Done():
		}
		timer.Stop()
	}
	waited = o.now().Sub(start)
	o.m.Observe("admission_wait_seconds", waited.Seconds())

	var once sync.Once
	return func(aborted bool) {
		once.Do(func() {
			o.mu.Lock()
			o.account()
			o.active--
			o.m.SetActive(o.active)
			now := o.now()
			if aborted {
				// The backend may still be generating for a client that went away.
				o.holdUntil = now.Add(o.cfg.CancelHold)
				o.m.Inc("aborted_requests_total")
			}
			o.mu.Unlock()
		})
	}, waited, pearl
}

func (o *Scheduler) runPreempt(op *preemptOp, reason string) {
	t0 := o.now()
	o.lifecycle.Lock() // an in-flight start finishes first, so the kill finds the container
	ctx, cancel := context.WithTimeout(context.Background(), o.cfg.ReleaseDeadline)
	err := o.pearl.Kill(ctx)
	released := false
	if err == nil {
		for ctx.Err() == nil {
			running, rerr := o.pearl.Running(ctx)
			if rerr == nil && !running {
				pids, gerr := o.gpu.ForeignPIDs(ctx)
				if gerr == nil && len(pids) == 0 {
					released = true
					break
				}
				err = gerr
			} else if rerr != nil {
				err = rerr
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	cancel()
	o.lifecycle.Unlock()
	took := o.now().Sub(t0)

	o.mu.Lock()
	o.preempt = nil
	o.endThrottle()
	if released {
		o.pearlUp = false
		o.m.Inc("pearl_stop_total", "reason", reason)
		o.m.Observe("pearl_preemption_duration_seconds", took.Seconds())
		o.log.Info("Pearl off the GPU", "reason", reason, "ms", took.Milliseconds())
		if o.state == StatePreempt {
			o.setState(StateBusy, "pearl_released")
		}
	} else {
		o.fault = "pearl_release_not_verified"
		o.m.Inc("scheduler_fail_closed_total", "reason", o.fault)
		o.log.Error("Pearl release not verified", "reason", reason, "ms", took.Milliseconds(), "err", errString(err))
		o.setState(StateFault, o.fault)
	}
	o.mu.Unlock()
	close(op.done)
	if released {
		rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = o.pearl.Remove(rctx)
		rcancel()
	}
}

// beginThrottle starts one stretch of throttling. Caller holds mu.
func (o *Scheduler) beginThrottle() *throttleOp {
	op := &throttleOp{frozen: make(chan struct{}), stop: make(chan struct{})}
	o.throttle = op
	o.throttleIdle = time.Time{}
	go o.runThrottle(op)
	return op
}

// endThrottle ends the current stretch, if any. Caller holds mu.
func (o *Scheduler) endThrottle() {
	if o.throttle != nil {
		close(o.throttle.stop)
		o.throttle = nil
	}
}

// throttleCurrent reports whether op is still the stretch in force and nothing is killing
// Pearl. Called with the lifecycle lock held, so a kill cannot slip in after the answer.
func (o *Scheduler) throttleCurrent(op *throttleOp) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.throttle == op && o.pearlUp && o.preempt == nil
}

// throttleFailed falls back to the kill: a Pearl that cannot be confirmed frozen is treated
// like one that has to leave the GPU.
func (o *Scheduler) throttleFailed(op *throttleOp, step string, err error) {
	o.mu.Lock()
	if o.throttle != op {
		o.mu.Unlock()
		return
	}
	o.m.Inc("pearl_throttle_fallback_kill_total", "step", step)
	o.log.Error("throttle failed; killing Pearl instead", "step", step, "err", errString(err))
	o.endThrottle()
	o.resuming = false
	kill := o.beginPreempt("throttle_failed")
	if o.fault == "" {
		o.setState(StatePreempt, "throttle_failed")
	}
	o.mu.Unlock()
	<-kill.done
}

// runThrottle freezes Pearl, then thaws it for ThrottleOn once per ThrottlePeriod until the
// stretch ends. The Docker calls are made under the lifecycle lock, like a start or a kill.
func (o *Scheduler) runThrottle(op *throttleOp) {
	t0 := o.now()
	freeze := func() (ok bool, err error) {
		o.lifecycle.Lock()
		defer o.lifecycle.Unlock()
		if !o.throttleCurrent(op) {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), o.cfg.PreemptionTimeout)
		defer cancel()
		return true, o.pearl.Pause(ctx)
	}
	ok, err := freeze()
	if err != nil {
		o.throttleFailed(op, "freeze", err)
	}
	if ok && err == nil {
		took := o.now().Sub(t0)
		o.m.Inc("pearl_throttle_total")
		o.m.Observe("pearl_freeze_duration_seconds", took.Seconds())
		o.log.Info("Pearl frozen", "reason", "flop_work", "ms", took.Milliseconds())
	}
	if !ok {
		// A kill overtook the freeze. The requests waiting on this freeze wait for the kill.
		o.mu.Lock()
		kill := o.preempt
		o.mu.Unlock()
		if kill != nil {
			<-kill.done
		}
	}
	close(op.frozen)
	if !ok || err != nil {
		return
	}
	for {
		o.mu.Lock()
		period, on, retune := o.cfg.ThrottlePeriod, o.cfg.ThrottleOn, o.retune
		o.mu.Unlock()
		wait := period - on
		if on <= 0 {
			wait = time.Hour // frozen throughout: nothing to do until the stretch ends
		}
		timer := time.NewTimer(wait)
		select {
		case <-op.stop:
			timer.Stop()
			return
		case <-retune:
			timer.Stop()
			continue // the operator changed the timing: a new period starts with the new values
		case <-timer.C:
		}
		// One slice: thaw, let the miner queue its next rounds, freeze again.
		o.lifecycle.Lock()
		if !o.throttleCurrent(op) {
			o.lifecycle.Unlock()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), o.cfg.PreemptionTimeout+on)
		step, err := "thaw", o.pearl.Unpause(ctx)
		if err == nil {
			time.Sleep(on)
			step, err = "refreeze", o.pearl.Pause(ctx)
		}
		cancel()
		o.lifecycle.Unlock()
		if err != nil {
			o.throttleFailed(op, step, err)
			return
		}
		o.m.Inc("pearl_throttle_slices_total")
	}
}

// runResume thaws Pearl for good once FLOP has been idle long enough.
func (o *Scheduler) runResume(op *throttleOp) {
	o.lifecycle.Lock()
	o.mu.Lock()
	if o.throttle != op || o.active > 0 || o.preempt != nil {
		// FLOP work, or a kill, arrived first.
		o.resuming = false
		o.mu.Unlock()
		o.lifecycle.Unlock()
		return
	}
	o.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), o.cfg.PreemptionTimeout)
	err := o.pearl.Unpause(ctx)
	cancel()
	o.lifecycle.Unlock()
	if err != nil {
		o.throttleFailed(op, "resume", err)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.resuming = false
	if o.throttle != op {
		return // a kill, or a request that froze Pearl again, took over meanwhile
	}
	o.endThrottle()
	o.m.Inc("pearl_resume_total")
	o.log.Info("Pearl thawed", "reason", "flop_idle")
	if o.state == StateThrottled {
		o.startedAt = o.now()
		o.setState(StateMining, "flop_idle")
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Tick advances the state machine. It never blocks on Docker or the GPU.
func (o *Scheduler) Tick() {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	o.account()

	if reason := o.unsafeReason(now); reason != "" {
		if o.state != StateUnknown && o.state != StateFault {
			o.m.Inc("scheduler_fail_closed_total", "reason", reason)
		}
		o.dryMining = false
		if o.pearlUp {
			o.beginPreempt(reason)
		}
		if o.fault == "" {
			o.setState(StateUnknown, reason)
		}
		return
	}
	if o.fault != "" {
		if o.pearlUp {
			o.beginPreempt("fault_retry")
		}
		o.setState(StateFault, o.fault)
		return
	}
	if o.preempt != nil {
		return
	}
	if !o.enabled && (o.pearlUp || o.dryMining) {
		o.dryMining = false
		if o.pearlUp {
			o.beginPreempt("kill_switch")
			o.setState(StatePreempt, "kill_switch")
			return
		}
	}
	if o.throttle != nil {
		if o.active > 0 || now.Before(o.holdUntil) {
			if !o.cfg.Throttle {
				// The operator switched to kill in the middle of FLOP work.
				o.beginPreempt("preemption_kill")
				o.setState(StatePreempt, "preemption_kill")
				return
			}
			o.throttleIdle = time.Time{}
			o.setState(StateThrottled, "flop_work")
			return
		}
		if !o.fast.PearlRunning && now.Sub(o.startedAt) > o.cfg.FastStaleAfter {
			o.endThrottle()
			o.pearlUp = false
			o.m.Inc("pearl_exit_total")
			o.log.Warn("Pearl container exited by itself while throttled")
			o.noteStartFailure(now, "pearl_exited")
			return
		}
		if o.throttleIdle.IsZero() {
			o.throttleIdle = now
		}
		if !o.resuming && now.Sub(o.throttleIdle) >= o.cfg.ThrottleResumeAfter {
			o.resuming = true
			go o.runResume(o.throttle)
		}
		return
	}
	if o.active > 0 || now.Before(o.holdUntil) {
		o.setState(StateBusy, "flop_work")
		return
	}
	switch o.state {
	case StateStarting:
		return // runStart owns this state
	case StateMining:
		if !o.cfg.DryRun && !o.fast.PearlRunning && now.Sub(o.startedAt) > o.cfg.FastStaleAfter {
			o.pearlUp = false
			o.m.Inc("pearl_exit_total")
			o.log.Warn("Pearl container exited by itself")
			o.noteStartFailure(now, "pearl_exited")
		}
		return
	case StateCooldown:
	default:
		if o.pearlUp { // startup reconciliation, or anything left behind
			o.beginPreempt("reconcile")
			return
		}
		o.idleSince = now
		o.setState(StateCooldown, "flop_idle")
		return
	}
	if !o.enabled || now.Sub(o.idleSince) < o.cfg.IdleCooldown || now.Before(o.nextStartAt) {
		return
	}
	if o.cfg.DryRun {
		o.dryMining = true
		o.m.Inc("pearl_start_total", "result", "dry_run")
		o.log.Info("dry run: would start Pearl")
		o.setState(StateMining, "dry_run")
		return
	}
	if o.fast.FreeMiB < o.cfg.MinFreeMiB {
		o.m.Inc("pearl_start_total", "result", "no_vram_headroom")
		o.nextStartAt = now.Add(o.cfg.StartBackoff)
		o.log.Warn("not starting Pearl: VRAM headroom", "free_mib", o.fast.FreeMiB, "need_mib", o.cfg.MinFreeMiB)
		return
	}
	o.pearlUp = true
	o.startedAt = now
	o.setState(StateStarting, "idle_cooldown_elapsed")
	go o.runStart()
}

// noteStartFailure applies backoff, and faults after too many failures in a row. Caller holds mu.
func (o *Scheduler) noteStartFailure(now time.Time, why string) {
	o.startFailures++
	o.nextStartAt = now.Add(o.cfg.StartBackoff * time.Duration(1<<min(o.startFailures-1, 6)))
	o.idleSince = now
	if o.startFailures >= o.cfg.MaxStartAttempts {
		o.fault = "pearl_start_failed"
		o.m.Inc("scheduler_fail_closed_total", "reason", o.fault)
		o.setState(StateFault, why)
		return
	}
	o.setState(StateCooldown, why)
}

func (o *Scheduler) runStart() {
	t0 := o.now()
	o.lifecycle.Lock()
	o.mu.Lock()
	if o.state != StateStarting || o.active > 0 || o.preempt != nil {
		// FLOP work arrived first. If a preemption is queued it will clear pearlUp.
		if o.preempt == nil {
			o.pearlUp = false
		}
		o.mu.Unlock()
		o.lifecycle.Unlock()
		return
	}
	o.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), o.cfg.StartTimeout)
	defer cancel()
	err := o.pearl.Start(ctx)
	o.lifecycle.Unlock()

	if err == nil {
		err = context.DeadlineExceeded
		for ctx.Err() == nil {
			o.mu.Lock()
			still := o.state == StateStarting
			o.mu.Unlock()
			if !still {
				return // preempted while starting; the preemption cleans up
			}
			if pids, gerr := o.gpu.ForeignPIDs(ctx); gerr == nil && len(pids) > 0 {
				err = nil
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state != StateStarting {
		return
	}
	if err != nil {
		o.m.Inc("pearl_start_total", "result", "failed")
		o.log.Error("Pearl start failed", "err", err.Error())
		o.beginPreempt("start_failed") // removes whatever was created, clears pearlUp
		o.noteStartFailure(o.now(), "start_failed")
		return
	}
	o.startFailures = 0
	o.m.Inc("pearl_start_total", "result", "ok")
	o.m.Observe("pearl_start_to_cuda_seconds", o.now().Sub(t0).Seconds())
	o.log.Info("Pearl mining", "start_ms", o.now().Sub(t0).Milliseconds())
	o.setState(StateMining, "pearl_cuda_context_seen")
}

// Shutdown gets Pearl off the GPU before the scheduler exits.
func (o *Scheduler) Shutdown() {
	o.mu.Lock()
	o.enabled = false
	var op *preemptOp
	if o.pearlUp {
		op = o.beginPreempt("shutdown")
	}
	o.mu.Unlock()
	if op != nil {
		<-op.done
	}
}
