package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePearl is a Pearl container and the GPU it occupies.
type fakePearl struct {
	mu        sync.Mutex
	running   bool
	starts    int
	kills     int
	killErr   error
	startErr  error
	killDelay time.Duration
	immortal  bool // survives SIGKILL: the GPU is never released
	paused    bool
	pauses    int
	unpauses  int
	pauseErr  error
	other     []int // compute processes of neither container: a GPU measurement
}

func (f *fakePearl) Pause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pauseErr != nil {
		return f.pauseErr
	}
	if !f.running {
		return errors.New("no such container")
	}
	f.pauses++
	f.paused = true
	return nil
}
func (f *fakePearl) Unpause(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running {
		return errors.New("no such container")
	}
	f.unpauses++
	f.paused = false
	return nil
}
func (f *fakePearl) frozen() (paused bool, pauses, unpauses int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused, f.pauses, f.unpauses
}

func (f *fakePearl) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakePearl) Kill(context.Context) error {
	time.Sleep(f.killDelay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kills++
	if f.killErr == nil && !f.immortal {
		f.running, f.paused = false, false
	}
	return f.killErr
}
func (f *fakePearl) Running(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, nil
}
func (f *fakePearl) Remove(context.Context) error { return nil }
func (f *fakePearl) Procs(context.Context) (GPUProcs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := GPUProcs{Other: append([]int(nil), f.other...)}
	if f.running {
		p.Pearl = []int{4242}
	}
	return p, nil
}

// measure puts a process of neither container on the GPU, or takes it off.
func (f *fakePearl) measure(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.other = nil
	if on {
		f.other = []int{777}
	}
}
func (f *fakePearl) counts() (starts, kills int, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.kills, f.running
}

type harness struct {
	t     *testing.T
	o     *Scheduler
	p     *fakePearl
	clock time.Time
	mu    sync.Mutex

	draining bool // what the worker's gpuRenewal says
}

func newHarness(t *testing.T, mut func(*Settings)) *harness {
	cfg := Settings{IdleCooldown: 10 * time.Second, PreemptionTimeout: time.Second, ReleaseDeadline: 300 * time.Millisecond,
		CancelHold: 60 * time.Second, StartTimeout: time.Second, StartBackoff: 5 * time.Second, MaxStartAttempts: 3,
		FastStaleAfter: 10 * time.Second, SlowStaleAfter: 60 * time.Second, RequireWorkerAlive: true, MinFreeMiB: 600,
		ForeignHold: 30 * time.Second, OutsideWorkPct: 10, OutsideWorkSamples: 5}
	if mut != nil {
		mut(&cfg)
	}
	h := &harness{t: t, p: &fakePearl{}, clock: time.Unix(1_800_000_000, 0)}
	h.o = NewScheduler(cfg, h.p, h.p, slog.New(slog.NewTextHandler(io.Discard, nil)), NewMetrics())
	h.o.now = func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.clock }
	h.healthy()
	return h
}

func (h *harness) advance(d time.Duration) { h.mu.Lock(); h.clock = h.clock.Add(d); h.mu.Unlock() }

// healthy reports fresh, good health, with the fake's own view of whether Pearl runs.
func (h *harness) healthy() {
	_, _, running := h.p.counts()
	h.o.SetFast(FastHealth{At: h.o.now(), DockerOK: true, GPUOK: true, PearlRunning: running, FreeMiB: 1800})
	h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: true, WorkerAlive: true, RenewalDraining: h.draining})
	p, _ := h.p.Procs(context.Background())
	h.o.SetProcs(ProcsHealth{At: h.o.now(), OK: true, Other: p.Other})
}

// settle ticks until the state stops being transitional.
func (h *harness) settle() State {
	h.t.Helper()
	for i := 0; i < 400; i++ {
		h.o.Tick()
		s := h.o.Snapshot()
		h.o.mu.Lock()
		busy := h.o.preempt != nil
		h.o.mu.Unlock()
		if s.State == StateFault { // FAULT keeps retrying the stop, so it never goes quiet
			return s.State
		}
		h.o.mu.Lock()
		busy = busy || h.o.resuming
		h.o.mu.Unlock()
		if !busy && s.State != StateStarting && s.State != StatePreempt {
			h.o.Tick()
			return h.o.Snapshot().State
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("did not settle, state %s", h.o.Snapshot().State)
	return ""
}

// mining brings the scheduler to PEARL_MINING.
func (h *harness) mining() {
	h.t.Helper()
	if s := h.settle(); s != StateCooldown {
		h.t.Fatalf("want cooldown after startup, got %s", s)
	}
	h.advance(11 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		h.t.Fatalf("want mining, got %s", s)
	}
	h.healthy()
}

func TestStartsPearlOnlyAfterCooldown(t *testing.T) {
	h := newHarness(t, nil)
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
	h.advance(9 * time.Second)
	h.healthy()
	h.settle()
	if starts, _, _ := h.p.counts(); starts != 0 {
		t.Fatal("started before the cooldown elapsed")
	}
	h.advance(2 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestStartupKillsLeftoverPearl(t *testing.T) {
	h := newHarness(t, nil)
	h.p.running = true // left behind by a previous run
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
	if _, kills, running := h.p.counts(); kills == 0 || running {
		t.Fatalf("leftover Pearl not stopped: kills=%d running=%v", kills, running)
	}
}

func TestAdmissionStopsPearlBeforeForwarding(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.p.killDelay = 50 * time.Millisecond
	release, _, _ := h.o.Admit(context.Background())
	if _, _, running := h.p.counts(); running {
		t.Fatal("request admitted while Pearl still on the GPU")
	}
	if s := h.o.Snapshot().State; s != StateBusy {
		t.Fatalf("got %s", s)
	}
	h.advance(time.Hour) // a long request: no restart while it is active
	h.healthy()
	h.settle()
	if starts, _, _ := h.p.counts(); starts != 1 {
		t.Fatal("Pearl restarted during an active request")
	}
	release(false)
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
	h.advance(11 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestBurstIsOnePreemption(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.p.killDelay = 30 * time.Millisecond
	_, killsBefore, _ := h.p.counts() // startup reconciliation already issued one
	var wg sync.WaitGroup
	releases := make(chan func(bool), 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, _ := h.o.Admit(context.Background())
			if _, _, running := h.p.counts(); running {
				t.Error("admitted while Pearl running")
			}
			releases <- r
		}()
	}
	wg.Wait()
	if _, kills, _ := h.p.counts(); kills-killsBefore != 1 {
		t.Fatalf("want one kill for the burst, got %d", kills-killsBefore)
	}
	close(releases)
	n := 0
	for r := range releases {
		n++
		if n < 12 {
			r(false)
			h.advance(time.Hour)
			h.healthy()
			if s := h.settle(); s != StateBusy {
				t.Fatalf("left busy with %d requests still active: %s", 12-n, s)
			}
			continue
		}
		r(false)
	}
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
}

func TestAbortedRequestKeepsPearlAway(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	release, _, _ := h.o.Admit(context.Background())
	release(true) // client went away; the backend may still be generating
	h.advance(30 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s inside the cancel hold", s)
	}
	h.advance(31 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
}

func TestUnhealthyOrUnknownStopsPearl(t *testing.T) {
	cases := map[string]func(h *harness){
		"backend unhealthy": func(h *harness) { h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: false, WorkerAlive: true}) },
		"worker not alive":  func(h *harness) { h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: true, WorkerAlive: false}) },
		"docker api":        func(h *harness) { h.o.SetFast(FastHealth{At: h.o.now(), GPUOK: true, FreeMiB: 1800}) },
		"gpu telemetry":     func(h *harness) { h.o.SetFast(FastHealth{At: h.o.now(), DockerOK: true}) },
		"stale health":      func(h *harness) { h.advance(2 * time.Minute) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.mining()
			breakIt(h)
			if s := h.settle(); s != StateUnknown {
				t.Fatalf("got %s", s)
			}
			if _, _, running := h.p.counts(); running {
				t.Fatal("Pearl still running")
			}
			h.advance(time.Hour)
			breakIt(h)
			h.settle()
			if starts, _, _ := h.p.counts(); starts != 1 {
				t.Fatal("Pearl started while FLOP safety was unknown")
			}
		})
	}
}

func TestUnverifiedReleaseIsAFault(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.p.immortal = true
	release, waited, _ := h.o.Admit(context.Background())
	if waited > 900*time.Millisecond {
		t.Fatalf("request held %s: admission must be bounded", waited)
	}
	release(false)
	if s := h.settle(); s != StateFault {
		t.Fatalf("got %s", s)
	}
	h.p.immortal = false
	h.advance(time.Hour)
	h.healthy()
	if s := h.settle(); s != StateFault {
		t.Fatalf("left FAULT without an operator: %s", s)
	}
	for i := 0; i < 200; i++ { // the retried stop now succeeds
		h.o.Tick()
		if _, _, running := h.p.counts(); !running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if starts, _, running := h.p.counts(); starts != 1 || running {
		t.Fatalf("starts=%d running=%v: FAULT must keep retrying the stop and never start", starts, running)
	}
	if s := h.o.Snapshot().State; s != StateFault {
		t.Fatalf("left FAULT after the stop succeeded: %s", s)
	}
	h.o.ClearFault()
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
}

func TestKillSwitchAndDryRun(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.o.SetEnabled(false)
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
	h.advance(time.Hour)
	h.healthy()
	h.settle()
	if starts, _, running := h.p.counts(); starts != 1 || running {
		t.Fatalf("kill switch ignored: starts=%d running=%v", starts, running)
	}

	d := newHarness(t, func(s *Settings) { s.DryRun = true })
	d.settle()
	d.advance(11 * time.Second)
	d.healthy()
	if s := d.settle(); s != StateMining {
		t.Fatalf("dry run should report the hypothetical state, got %s", s)
	}
	release, _, _ := d.o.Admit(context.Background())
	release(false)
	if starts, kills, _ := d.p.counts(); starts != 0 || kills != 0 {
		t.Fatalf("dry run touched Pearl: starts=%d kills=%d", starts, kills)
	}
}

func TestStartFailuresBackOffThenFault(t *testing.T) {
	h := newHarness(t, nil)
	h.p.startErr = errors.New("no such image")
	h.settle()
	for i := 0; i < 3; i++ {
		h.advance(10 * time.Minute)
		h.healthy()
		h.settle()
	}
	if s := h.o.Snapshot().State; s != StateFault {
		t.Fatalf("got %s after repeated start failures", s)
	}
	if starts, _, _ := h.p.counts(); starts != 3 {
		t.Fatalf("want 3 attempts, got %d", starts)
	}
}

func TestNoVRAMHeadroomNoStart(t *testing.T) {
	h := newHarness(t, nil)
	h.settle()
	h.advance(11 * time.Second)
	h.o.SetFast(FastHealth{At: h.o.now(), DockerOK: true, GPUOK: true, FreeMiB: 200})
	h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: true, WorkerAlive: true})
	h.settle()
	if starts, _, _ := h.p.counts(); starts != 0 {
		t.Fatal("started without VRAM headroom")
	}
}

func TestWorkerStatus(t *testing.T) {
	cases := map[string]struct {
		handler  http.HandlerFunc
		ok       bool
		draining bool
	}{
		"diagnostics answer": {func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"schema":"flop.session-diagnostics.v1","capacity":50}`)
		}, true, false},
		"draining for a GPU measurement": {func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"schema":"flop.session-diagnostics.v1","gpuRenewal":{"due":true,"draining":true,"postponements":2,"lastAnswer":null}}`)
		}, true, true},
		"endpoint removed":  {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }, false, false},
		"other JSON on 200": {func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"ok":true}`) }, false, false},
		"no answer in time": {func(w http.ResponseWriter, _ *http.Request) { time.Sleep(300 * time.Millisecond) }, false, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			defer srv.Close()
			r, err := workerStatus(context.Background(), srv.URL, "tok", 100*time.Millisecond)
			if (err == nil) != c.ok || r.Draining != c.draining {
				t.Fatalf("workerStatus = %+v, %v; want ok = %v, draining = %v", r, err, c.ok, c.draining)
			}
			if c.draining && (!r.Due || r.Postponements != 2) {
				t.Fatalf("gpuRenewal not read: %+v", r)
			}
		})
	}
}

// throttled is a harness in throttle mode, already mining. The period and the slice are real
// time; the resume delay runs on the fake clock.
func throttled(t *testing.T, mut func(*Settings)) *harness {
	h := newHarness(t, func(s *Settings) {
		s.Throttle, s.ThrottlePeriod, s.ThrottleOn, s.ThrottleResumeAfter = true, 30*time.Millisecond, 5*time.Millisecond, 5*time.Second
		if mut != nil {
			mut(s)
		}
	})
	h.mining()
	return h
}

func TestThrottleFreezesInsteadOfKilling(t *testing.T) {
	h := throttled(t, nil)
	_, killsBefore, _ := h.p.counts()
	release, _, _ := h.o.Admit(context.Background())
	if paused, _, _ := h.p.frozen(); !paused {
		t.Fatal("request admitted before Pearl was frozen")
	}
	if s := h.o.Snapshot().State; s != StateThrottled {
		t.Fatalf("got %s", s)
	}
	time.Sleep(150 * time.Millisecond) // several periods: Pearl gets its slices while FLOP is busy
	h.healthy()
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("got %s during the request", s)
	}
	if _, pauses, unpauses := h.p.frozen(); unpauses < 2 || pauses < unpauses {
		t.Fatalf("want slices while busy, got pauses=%d unpauses=%d", pauses, unpauses)
	}
	release(false)
	h.o.Tick() // the idle time counts from the first tick after the request
	h.advance(4 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("thawed before throttle_resume_after: %s", s)
	}
	h.advance(2 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
	if paused, _, _ := h.p.frozen(); paused {
		t.Fatal("Pearl left frozen after the resume")
	}
	if starts, kills, running := h.p.counts(); starts != 1 || kills != killsBefore || !running {
		t.Fatalf("throttle must keep the container: starts=%d kills=%d running=%v", starts, kills-killsBefore, running)
	}
	_, pauses, unpauses := h.p.frozen()
	time.Sleep(100 * time.Millisecond)
	if _, p2, u2 := h.p.frozen(); p2 != pauses || u2 != unpauses {
		t.Fatal("the slice loop kept running after the resume")
	}
}

func TestThrottleBurstAndAbortedRequest(t *testing.T) {
	h := throttled(t, func(s *Settings) { s.ThrottleOn = 0 }) // frozen throughout: exact counts
	var wg sync.WaitGroup
	releases := make(chan func(bool), 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, _ := h.o.Admit(context.Background())
			if paused, _, _ := h.p.frozen(); !paused {
				t.Error("admitted while Pearl was not frozen")
			}
			releases <- r
		}()
	}
	wg.Wait()
	close(releases)
	if _, pauses, unpauses := h.p.frozen(); pauses != 1 || unpauses != 0 {
		t.Fatalf("want one freeze for the burst, got pauses=%d unpauses=%d", pauses, unpauses)
	}
	first := true
	for r := range releases {
		r(first) // one of them ends abnormally
		first = false
	}
	h.advance(30 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("got %s inside the cancel hold", s)
	}
	h.advance(31 * time.Second) // hold over; the resume delay starts now
	h.healthy()
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("got %s", s)
	}
	h.advance(6 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestThrottleFallsBackToKill(t *testing.T) {
	h := throttled(t, nil)
	h.p.pauseErr = errors.New("cannot freeze")
	release, _, _ := h.o.Admit(context.Background())
	if _, _, running := h.p.counts(); running {
		t.Fatal("request admitted with Pearl neither frozen nor gone")
	}
	release(false)
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
}

func TestThrottledPearlIsKilledWhenUnsafe(t *testing.T) {
	for name, breakIt := range map[string]func(h *harness){
		"backend unhealthy": func(h *harness) { h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: false, WorkerAlive: true}) },
		"kill switch":       func(h *harness) { h.o.SetEnabled(false) },
	} {
		t.Run(name, func(t *testing.T) {
			h := throttled(t, nil)
			release, _, _ := h.o.Admit(context.Background())
			defer release(false)
			breakIt(h)
			h.settle()
			if _, _, running := h.p.counts(); running {
				t.Fatal("a throttled Pearl must still be killed")
			}
			if snap := h.o.Snapshot(); snap.Throttled || snap.State == StateThrottled {
				t.Fatalf("still throttled: %+v", snap.State)
			}
			_, pauses, unpauses := h.p.frozen()
			time.Sleep(100 * time.Millisecond)
			if _, p2, u2 := h.p.frozen(); p2 != pauses || u2 != unpauses {
				t.Fatal("the slice loop kept running after the kill")
			}
		})
	}
}

func TestRequestDuringResumeFreezesAgain(t *testing.T) {
	h := throttled(t, func(s *Settings) { s.ThrottleOn = 0 })
	release, _, _ := h.o.Admit(context.Background())
	release(false)
	h.o.Tick() // notes the idle time
	h.advance(6 * time.Second)
	h.healthy()
	h.o.Tick() // starts the resume
	release, _, _ = h.o.Admit(context.Background())
	if paused, _, _ := h.p.frozen(); !paused {
		t.Fatal("request admitted during the resume with Pearl thawed")
	}
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("got %s", s)
	}
	release(false)
	h.o.Tick()
	h.advance(6 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
	if paused, _, _ := h.p.frozen(); paused {
		t.Fatal("Pearl left frozen")
	}
}

// The time counters: every second is booked under the state it was spent in, and FLOP's busy
// time is the time with a request in flight, without the hold that follows an aborted one.
func TestStateAndBusyTimeAreCounted(t *testing.T) {
	h := throttled(t, nil)
	m := h.o.m
	state := func(s State) float64 { return m.counter("scheduler_state_seconds_total", "state", string(s)) }
	total := func() (sum float64) {
		for _, s := range allStates {
			sum += state(s)
		}
		return sum
	}
	start := h.o.now()
	base, mining0 := total(), state(StateMining)

	h.advance(30 * time.Second)
	h.healthy()
	h.o.Tick()
	if got := state(StateMining) - mining0; !near(got, 30) {
		t.Fatalf("mining time %v s, want 30", got)
	}

	// A 12 s turn that meets a mining Pearl. No tick in between: the counters are exact at
	// the change, they do not wait for the next tick.
	release, _, pearl := h.o.Admit(context.Background())
	if pearl != PearlThrottled {
		t.Fatalf("request met Pearl %q, want %q", pearl, PearlThrottled)
	}
	h.advance(12 * time.Second)
	release(false)
	if got := m.counter("flop_busy_seconds_total"); !near(got, 12) {
		t.Fatalf("busy time %v s, want 12", got)
	}
	h.healthy()
	h.o.Tick()
	if got := state(StateThrottled); !near(got, 12) {
		t.Fatalf("throttled time %v s, want 12", got)
	}

	// Idle again: nothing more is busy time, and the states still add up to the wall clock.
	h.advance(20 * time.Second)
	h.healthy()
	h.o.Tick()
	if got := m.counter("flop_busy_seconds_total"); !near(got, 12) {
		t.Fatalf("busy time grew while idle: %v s", got)
	}
	if got, want := total()-base, h.o.now().Sub(start).Seconds(); !near(got, want) {
		t.Fatalf("states add up to %v s, wall clock %v s", got, want)
	}
}

func TestAdmitReportsWhatItMet(t *testing.T) {
	h := newHarness(t, nil) // kill mode
	h.mining()
	release, _, pearl := h.o.Admit(context.Background())
	if pearl != PearlPreempted {
		t.Fatalf("mining Pearl in kill mode: %q, want %q", pearl, PearlPreempted)
	}
	// A second request of the same burst finds Pearl gone.
	r2, _, pearl := h.o.Admit(context.Background())
	if pearl != PearlAbsent {
		t.Fatalf("after the kill: %q, want %q", pearl, PearlAbsent)
	}
	release(false)
	r2(false)
}

func TestThrottleTimingChangesAtRunTime(t *testing.T) {
	h := throttled(t, func(s *Settings) { s.ThrottleOn = 0 }) // frozen throughout
	release, _, _ := h.o.Admit(context.Background())
	defer release(false)
	time.Sleep(100 * time.Millisecond)
	if _, _, unpauses := h.p.frozen(); unpauses != 0 {
		t.Fatalf("throttle_on 0 must keep Pearl frozen, got %d thaws", unpauses)
	}
	// A slice per period, in the stretch that is under way and waits out a long timer.
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error { th.On = 5 * time.Millisecond; return nil }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, _, unpauses := h.p.frozen(); unpauses < 2 {
		t.Fatalf("want slices after the change, got %d thaws", unpauses)
	}
	// And back to frozen throughout.
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error { th.On = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // a slice that was under way ends
	paused, _, unpauses := h.p.frozen()
	time.Sleep(150 * time.Millisecond)
	if _, _, u2 := h.p.frozen(); !paused || u2 != unpauses {
		t.Fatalf("want Pearl frozen throughout again: paused=%v thaws %d -> %d", paused, unpauses, u2)
	}
	// A change that does not validate leaves everything as it was.
	before := h.o.Throttling()
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error { th.On = th.Period; return nil }); err == nil {
		t.Fatal("throttle_on as long as throttle_period was accepted")
	}
	if got := h.o.Throttling(); got != before {
		t.Fatalf("rejected change was applied: %+v", got)
	}
}

func TestPreemptionModeChangesAtRunTime(t *testing.T) {
	// kill -> throttle: the next request freezes Pearl.
	h := newHarness(t, nil)
	h.mining()
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error {
		*th = Throttling{Throttle: true, Period: 30 * time.Millisecond, On: 0, ResumeAfter: 5 * time.Second}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, killsBefore, _ := h.p.counts()
	release, _, pearl := h.o.Admit(context.Background())
	if paused, _, _ := h.p.frozen(); pearl != PearlThrottled || !paused {
		t.Fatalf("request met Pearl %q, paused=%v", pearl, paused)
	}
	// throttle -> kill during that request: Pearl leaves the GPU without waiting for another one.
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error { th.Throttle = false; return nil }); err != nil {
		t.Fatal(err)
	}
	h.healthy()
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	if _, kills, running := h.p.counts(); kills != killsBefore+1 || running {
		t.Fatalf("want Pearl killed: kills=%d running=%v", kills-killsBefore, running)
	}
	if h.o.Snapshot().Throttled {
		t.Fatal("still throttled after the kill")
	}
	release(false)

	// throttle -> kill while throttled and a new request arrives before any tick.
	h = throttled(t, func(s *Settings) { s.ThrottleOn = 0 })
	r1, _, _ := h.o.Admit(context.Background())
	if _, err := h.o.UpdateThrottling(func(th *Throttling) error { th.Throttle = false; return nil }); err != nil {
		t.Fatal(err)
	}
	r2, _, pearl := h.o.Admit(context.Background())
	if _, _, running := h.p.counts(); pearl != PearlPreempted || running {
		t.Fatalf("request met Pearl %q, running=%v", pearl, running)
	}
	r1(false)
	r2(false)
}

func TestThrottleEndpoint(t *testing.T) {
	h := throttled(t, nil)
	srv := httptest.NewServer(throttleHandler(h.o, "/etc/x/config.yaml"))
	defer srv.Close()
	call := func(method, query string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+query, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := call("GET", ""); code != 200 || body != `{"preemption":"throttle","throttle_period":"30ms","throttle_on":"5ms","throttle_resume_after":"5s"}`+"\n" {
		t.Fatalf("GET: %d %s", code, body)
	}
	code, body := call("POST", "?throttle_period=10s&throttle_on=500ms")
	want := Throttling{Throttle: true, Period: 10 * time.Second, On: 500 * time.Millisecond, ResumeAfter: 5 * time.Second}
	if got := h.o.Throttling(); code != 200 || got != want {
		t.Fatalf("POST: %d %s, in force %+v", code, body, got)
	}
	if !strings.Contains(body, `"throttle_on":"500ms"`) || !strings.Contains(body, "/etc/x/config.yaml") {
		t.Fatalf("reply must show the settings and name the config file: %s", body)
	}
	if code, _ := call("POST", "?preemption=kill"); code != 200 || h.o.Throttling().Throttle {
		t.Fatalf("POST preemption=kill: %d", code)
	}
	want.Throttle = false
	for _, bad := range []string{"", "?throttle_on=10s", "?throttle_on=-1s", "?throttle_on=5", "?preemption=pause", "?throtle_on=1s", "?throttle_on=1s&throttle_period=fast"} {
		if code, body := call("POST", bad); code != 400 {
			t.Fatalf("POST %q: %d %s", bad, code, body)
		}
		if got := h.o.Throttling(); got != want {
			t.Fatalf("POST %q changed the settings: %+v", bad, got)
		}
	}
	if code, _ := call("DELETE", ""); code != 405 {
		t.Fatalf("DELETE: %d", code)
	}
}
