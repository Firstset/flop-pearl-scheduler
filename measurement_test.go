package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Tests for GPU work that does not pass the proxy: FLOP's GPU measurement, a draining worker,
// a worker that calls the backend directly; and for what a restart must not forget.

func TestMeasurementFreezesPearlWithoutThaws(t *testing.T) {
	h := throttled(t, nil) // a 5 ms thaw every 30 ms while FLOP is busy
	_, killsBefore, _ := h.p.counts()
	h.p.measure(true)
	h.healthy() // the look at the GPU's processes that finds the measurement
	waitFor(t, "Pearl frozen", func() bool { paused, _, _ := h.p.frozen(); return paused })
	if s := h.o.Snapshot(); s.State != StateThrottled || s.GPUBusy != reasonForeign {
		t.Fatalf("got state %s, busy %q", s.State, s.GPUBusy)
	}
	time.Sleep(150 * time.Millisecond) // five periods
	h.healthy()
	h.settle()
	if paused, pauses, unpauses := h.p.frozen(); !paused || unpauses != 0 || pauses != 1 {
		t.Fatalf("a thaw during the measurement: paused=%v pauses=%d unpauses=%d", paused, pauses, unpauses)
	}

	// The process has gone. The work is taken to last for the hold, still without a thaw.
	h.p.measure(false)
	h.healthy()
	h.advance(29 * time.Second)
	h.healthy()
	time.Sleep(100 * time.Millisecond)
	if s := h.settle(); s != StateThrottled {
		t.Fatalf("got %s during the hold", s)
	}
	if _, _, unpauses := h.p.frozen(); unpauses != 0 {
		t.Fatalf("a thaw during the hold: unpauses=%d", unpauses)
	}

	// After the hold Pearl is thawed for good once throttle_resume_after has passed.
	h.advance(2 * time.Second)
	h.healthy()
	h.settle()
	h.advance(6 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s after the measurement", s)
	}
	if paused, _, _ := h.p.frozen(); paused {
		t.Fatal("Pearl left frozen")
	}
	if starts, kills, running := h.p.counts(); starts != 1 || kills != killsBefore || !running {
		t.Fatalf("the freeze must keep the container: starts=%d kills=%d running=%v", starts, kills-killsBefore, running)
	}
}

func TestMeasurementStopsThawsOfARunningThrottle(t *testing.T) {
	h := throttled(t, nil)
	release, _, _ := h.o.Admit(context.Background())
	defer release(false)
	waitFor(t, "a slice", func() bool { _, _, unpauses := h.p.frozen(); return unpauses >= 1 })
	h.p.measure(true)
	h.healthy()
	time.Sleep(20 * time.Millisecond) // a slice that was under way ends
	_, _, before := h.p.frozen()
	time.Sleep(150 * time.Millisecond)
	if paused, _, after := h.p.frozen(); !paused || after != before {
		t.Fatalf("thaws went on during the measurement: paused=%v unpauses %d -> %d", paused, before, after)
	}
	// Without the measurement the request alone gets its slices again.
	h.p.measure(false)
	h.healthy()
	h.advance(31 * time.Second)
	h.healthy()
	waitFor(t, "slices again", func() bool { _, _, unpauses := h.p.frozen(); return unpauses > before })
}

func TestMeasurementKillsPearlInKillMode(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.p.measure(true)
	h.healthy()
	// The stop is verified although the measurement's process is on the GPU: it is not Pearl's.
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	if _, _, running := h.p.counts(); running {
		t.Fatal("Pearl still running during the measurement")
	}
	if snap := h.o.Snapshot(); snap.Fault != "" || snap.GPUBusy != reasonForeign || !reflect.DeepEqual(snap.Procs.Other, []int{777}) {
		t.Fatalf("got %+v", snap)
	}
	h.advance(time.Hour) // however long it runs, Pearl stays away
	h.healthy()
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	h.p.measure(false)
	h.healthy()
	h.advance(31 * time.Second) // the hold
	h.healthy()
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s after the hold", s)
	}
	h.advance(11 * time.Second) // the idle cooldown
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestNoStartWhileMeasuring(t *testing.T) {
	h := newHarness(t, nil)
	h.settle()
	h.p.measure(true)
	h.healthy()
	h.advance(time.Minute)
	h.healthy()
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	if starts, _, _ := h.p.counts(); starts != 0 {
		t.Fatal("Pearl started next to a GPU measurement")
	}
}

func TestDrainingWorkerTakesTheGPU(t *testing.T) {
	t.Run("kill", func(t *testing.T) {
		h := newHarness(t, nil)
		h.mining()
		h.draining = true
		h.healthy()
		if s := h.settle(); s != StateBusy {
			t.Fatalf("got %s", s)
		}
		if _, _, running := h.p.counts(); running {
			t.Fatal("Pearl still running while the worker drains for a measurement")
		}
		h.draining = false
		h.healthy()
		h.settle()
		h.advance(11 * time.Second)
		h.healthy()
		if s := h.settle(); s != StateMining {
			t.Fatalf("got %s after the drain", s)
		}
	})
	t.Run("throttle", func(t *testing.T) {
		h := throttled(t, nil)
		h.draining = true
		h.healthy()
		h.settle()
		waitFor(t, "Pearl frozen", func() bool { paused, _, _ := h.p.frozen(); return paused })
		if s := h.o.Snapshot(); s.State != StateThrottled || s.GPUBusy != reasonDraining {
			t.Fatalf("got state %s, busy %q", s.State, s.GPUBusy)
		}
		// Draining is not measuring: Pearl keeps its slices until the measurement's process shows.
		waitFor(t, "slices while draining", func() bool { _, _, unpauses := h.p.frozen(); return unpauses >= 2 })
	})
}

func TestBackendBusyOutsideTheProxy(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()

	// A request in the proxy explains the backend's work.
	release, _, _ := h.o.Admit(context.Background())
	for i := 0; i < 10; i++ {
		h.o.NoteBackendActivity(90)
	}
	release(false)
	if busy := h.o.Snapshot().GPUBusy; busy != "" {
		t.Fatalf("busy %q after an ordinary request", busy)
	}
	h.advance(11 * time.Second)
	h.healthy()
	h.settle()
	h.advance(11 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}

	// A sample or two after a request, and an idle backend, are nothing.
	for _, pct := range []float64{90, 90, 90, 90, 0, 90, 90, 3, 9} {
		h.o.NoteBackendActivity(pct)
	}
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s after stray samples", s)
	}

	// Five working samples in a row and nothing in the proxy: the worker goes around it.
	for i := 0; i < 5; i++ {
		h.o.NoteBackendActivity(60)
	}
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	if _, _, running := h.p.counts(); running {
		t.Fatal("Pearl still running next to FLOP work the proxy cannot see")
	}
	if busy := h.o.Snapshot().GPUBusy; busy != reasonBypassed {
		t.Fatalf("busy %q", busy)
	}
	// It lasts for the cancel hold after the last such sample.
	h.advance(59 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateBusy {
		t.Fatalf("got %s", s)
	}
	h.advance(2 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s", s)
	}
}

// A turn shorter than the sampling interval has ended when the sample that shows its work
// arrives. A run of such turns is not work outside the proxy.
func TestShortRequestsExplainTheBackendsWork(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	for i := 0; i < 12; i++ {
		release, _, _ := h.o.Admit(context.Background())
		h.advance(600 * time.Millisecond)
		release(false)
		h.advance(400 * time.Millisecond)
		h.healthy()
		h.o.NoteBackendActivity(60) // the second that held the turn
	}
	if busy := h.o.Snapshot().GPUBusy; busy != "" {
		t.Fatalf("short requests through the proxy were taken for a bypass: %q", busy)
	}
	// Once the turns stop, the same activity is unexplained again.
	for i := 0; i < 8; i++ {
		h.advance(time.Second)
		h.healthy()
		h.o.NoteBackendActivity(60)
	}
	if busy := h.o.Snapshot().GPUBusy; busy != reasonBypassed {
		t.Fatalf("busy %q", busy)
	}
}

// The hold runs from the look that found the process gone, however long ago the last look
// that saw it was.
func TestMeasurementHoldStartsWhenTheProcessIsGone(t *testing.T) {
	h := newHarness(t, nil)
	h.mining()
	h.p.measure(true)
	h.healthy()
	h.settle()
	h.advance(8 * time.Second) // looks failed or were late, but not long enough to be stale
	refreshFastAndSlow(h)
	h.p.measure(false)
	h.healthy()
	h.advance(29 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateBusy || h.o.Snapshot().GPUBusy != reasonForeign {
		t.Fatalf("the hold ended early: state %s, busy %q", s, h.o.Snapshot().GPUBusy)
	}
	h.advance(2 * time.Second)
	h.healthy()
	if s := h.settle(); s != StateCooldown {
		t.Fatalf("got %s after the hold", s)
	}
}

func TestProxyThatCannotListenEndsTheScheduler(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	errc := make(chan error, 1)
	g := &listenGate{addr: taken.Addr().String(), log: slog.New(slog.NewTextHandler(io.Discard, nil)), m: NewMetrics(), errc: errc,
		srv:       &http.Server{},
		accepting: func(context.Context) (bool, bool) { return true, true }}
	defer g.close()
	for i := 0; i < 3; i++ { // more passes than errc holds: none of them may block
		if g.sync(context.Background()) {
			t.Fatal("reported listening on an address that is taken")
		}
	}
	select {
	case <-errc:
	default:
		t.Fatal("a proxy that cannot listen while the backend does must end the scheduler")
	}
}

func TestGPUProcessIntervalDefault(t *testing.T) {
	example, err := os.ReadFile("config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	load := func(old, new string) (*Config, error) {
		t.Helper()
		text := string(example)
		for _, line := range []string{"  gpu_process_interval: 1s", old} {
			i := strings.Index(text, line)
			if i < 0 {
				t.Fatalf("config.example.yaml has no line %q", line)
			}
			j := i + strings.Index(text[i:], "\n")
			repl := ""
			if line == old {
				repl = new
			}
			text = text[:i] + repl + text[j:]
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(path)
	}
	// A file from before the key existed, with a fast interval shorter than the new default.
	c, err := load("  fast_health_interval: 2s", "  fast_health_interval: 500ms")
	if err != nil || c.Scheduling.GPUProcessInterval != 500*time.Millisecond {
		t.Fatalf("got %v, %v", c, err)
	}
	if c, err = load("  fast_health_interval: 2s", "  fast_health_interval: 2s"); err != nil || c.Scheduling.GPUProcessInterval != time.Second {
		t.Fatalf("got %v, %v", c, err)
	}
	// Set by hand and too long: still an error.
	if _, err = load("  fast_health_interval: 2s", "  fast_health_interval: 500ms\n  gpu_process_interval: 1s"); err == nil {
		t.Fatal("a gpu_process_interval longer than fast_health_interval must be refused")
	}
}

func TestBypassCheckCanBeSwitchedOff(t *testing.T) {
	h := newHarness(t, func(s *Settings) { s.OutsideWorkPct = 0 })
	h.mining()
	for i := 0; i < 20; i++ {
		h.o.NoteBackendActivity(100)
	}
	if s := h.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestUnknownGPUProcessesStopPearl(t *testing.T) {
	for name, break_ := range map[string]func(h *harness){
		"failing": func(h *harness) { h.o.SetProcs(ProcsHealth{At: h.o.now(), OK: false}) },
		"stale":   func(h *harness) { h.advance(11 * time.Second); refreshFastAndSlow(h) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.mining()
			break_(h)
			if s := h.settle(); s != StateUnknown {
				t.Fatalf("got %s", s)
			}
			if _, _, running := h.p.counts(); running {
				t.Fatal("Pearl running although the GPU's processes are unknown")
			}
		})
	}
}

func refreshFastAndSlow(h *harness) {
	_, _, running := h.p.counts()
	h.o.SetFast(FastHealth{At: h.o.now(), DockerOK: true, GPUOK: true, PearlRunning: running, FreeMiB: 1800})
	h.o.SetSlow(SlowHealth{At: h.o.now(), BackendOK: true, WorkerAlive: true})
}

func TestFaultAndKillSwitchSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "state.json")
	save := func(s SavedState) error { return saveState(path, s) }

	h := newHarness(t, nil)
	h.o.Persist(loadState(path), save)
	h.mining()
	h.o.Switch(false)
	if got := loadState(path); !got.PearlOff {
		t.Fatalf("the kill switch was not written: %+v", got)
	}
	h.settle()
	h.p.immortal = true // the next stop cannot be verified
	h.p.running = true
	h.o.mu.Lock()
	h.o.pearlUp = true
	h.o.mu.Unlock()
	if s := h.settle(); s != StateFault {
		t.Fatalf("got %s", s)
	}
	if got := loadState(path); got != (SavedState{Fault: "pearl_release_not_verified", PearlOff: true}) {
		t.Fatalf("state file: %+v", got)
	}

	// The restart: a new scheduler, the same file.
	h2 := newHarness(t, nil)
	h2.p.killDelay = 50 * time.Millisecond // a slow Docker: stops outlast the calls below
	h2.o.Persist(loadState(path), save)
	if s := h2.settle(); s != StateFault {
		t.Fatalf("got %s after the restart", s)
	}
	if snap := h2.o.Snapshot(); snap.Enabled || !snap.OffByOperator || snap.Fault != "pearl_release_not_verified" {
		t.Fatalf("got %+v", snap)
	}
	h2.o.ClearFault()
	// The stop that the restored fault retried may still be under way: until it has ended the
	// state keeps reading FAULT.
	waitFor(t, "the fault to be left", func() bool { h2.o.Tick(); return h2.o.Snapshot().State != StateFault })
	h2.advance(time.Minute)
	h2.healthy()
	h2.settle()
	if starts, _, _ := h2.p.counts(); starts != 0 {
		t.Fatal("Pearl started although an operator had switched it off before the restart")
	}
	h2.o.Switch(true)
	if got := loadState(path); got != (SavedState{}) {
		t.Fatalf("state file after clearing both: %+v", got)
	}
	h2.settle()
	h2.advance(11 * time.Second)
	h2.healthy()
	if s := h2.settle(); s != StateMining {
		t.Fatalf("got %s", s)
	}
}

func TestStateFile(t *testing.T) {
	dir := t.TempDir()
	if got := loadState(filepath.Join(dir, "missing.json")); got != (SavedState{}) {
		t.Fatalf("a missing file must be an empty state, got %+v", got)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{\"fault\": "), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadState(bad); got.Fault != "state_file_unreadable" {
		t.Fatalf("an unreadable file must be a fault, got %+v", got)
	}

	// A file that cannot be written is logged and tried again; nothing else changes.
	h := newHarness(t, nil)
	var fail atomic.Bool
	var writes atomic.Int32
	fail.Store(true)
	h.o.Persist(SavedState{}, func(SavedState) error {
		writes.Add(1)
		if fail.Load() {
			return errors.New("read-only file system")
		}
		return nil
	})
	h.o.Switch(false)
	h.settle()
	if h.o.Snapshot().Enabled || writes.Load() < 2 {
		t.Fatalf("enabled=%v writes=%d", h.o.Snapshot().Enabled, writes.Load())
	}
	fail.Store(false)
	h.o.Tick()
	n := writes.Load()
	h.o.Tick()
	if writes.Load() != n {
		t.Fatal("written again although nothing changed")
	}
}

func TestClassifyGPUProcesses(t *testing.T) {
	var owners map[int]string
	calls := 0
	flop, pearl := map[int]bool{10: true}, map[int]bool{20: true}
	containers := func() (map[int]bool, map[int]bool, error) { calls++; return flop, pearl, nil }
	step := func(pids []int, wantPearl, wantOther []int, wantCalls int) {
		t.Helper()
		got, err := classify(pids, &owners, containers)
		if err != nil || !reflect.DeepEqual(got.Pearl, wantPearl) || !reflect.DeepEqual(got.Other, wantOther) || calls != wantCalls {
			t.Fatalf("classify(%v) = %+v, %v after %d Docker calls; want pearl %v, other %v, %d calls", pids, got, err, calls, wantPearl, wantOther, wantCalls)
		}
	}
	step(nil, nil, nil, 0)
	step([]int{10}, nil, nil, 1)
	step([]int{10, 20}, []int{20}, nil, 2)
	step([]int{10, 20}, []int{20}, nil, 2) // known processes: Docker is not asked
	// Pearl's container is killed and removed; its process is still listed for a moment.
	pearl = map[int]bool{}
	step([]int{10, 20}, []int{20}, nil, 2)
	// A measurement starts next to it: neither container's.
	step([]int{10, 20, 30}, []int{20}, []int{30}, 3)
	step([]int{10, 30}, nil, []int{30}, 4) // looked up again for as long as it is there
	step([]int{10}, nil, nil, 4)
	// A process that was Pearl's and has left is forgotten: the PID may come back as anything.
	step([]int{10, 20}, nil, []int{20}, 5)

	owners = nil
	_, err := classify([]int{5}, &owners, func() (map[int]bool, map[int]bool, error) { return nil, nil, errors.New("docker") })
	if err == nil {
		t.Fatal("a Docker error must not read as an empty GPU")
	}
}

func TestProxyListensOnlyWhileTheBackendDoes(t *testing.T) {
	reserve := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	backendAddr, proxyAddr := reserve(), reserve()
	refused := func(addr string) bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return false
		}
		return true
	}
	var dockerDown atomic.Bool
	errc := make(chan error, 1)
	g := &listenGate{addr: proxyAddr, log: slog.New(slog.NewTextHandler(io.Discard, nil)), m: NewMetrics(), errc: errc,
		srv: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })},
		accepting: func(ctx context.Context) (bool, bool) {
			if dockerDown.Load() {
				return false, false
			}
			return !refused(backendAddr), true
		}}
	defer g.close()

	// The backend's container runs and its port is closed: the model is not loaded.
	if g.sync(context.Background()) || !refused(proxyAddr) {
		t.Fatal("the proxy accepts connections although the backend refuses them")
	}
	backend, err := net.Listen("tcp", backendAddr)
	if err != nil {
		t.Fatal(err)
	}
	if !g.sync(context.Background()) {
		t.Fatal("the proxy does not listen although the backend does")
	}
	resp, err := http.Get("http://" + proxyAddr + "/health")
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("request through the opened listener: %v", err)
	}
	resp.Body.Close()

	// Docker does not answer: the listener stays as it is.
	dockerDown.Store(true)
	if !g.sync(context.Background()) || refused(proxyAddr) {
		t.Fatal("the proxy closed although the backend's state is unknown")
	}
	dockerDown.Store(false)

	// The model is unloaded for a measurement.
	backend.Close()
	if g.sync(context.Background()) || !refused(proxyAddr) {
		t.Fatal("the proxy still accepts connections after the backend stopped")
	}
	// And loaded again: the same server serves on a new listener.
	if backend, err = net.Listen("tcp", backendAddr); err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if !g.sync(context.Background()) || refused(proxyAddr) {
		t.Fatal("the proxy did not come back with the backend")
	}
	select {
	case err := <-errc:
		t.Fatalf("closing the listener was reported as a failure: %v", err)
	default:
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}
