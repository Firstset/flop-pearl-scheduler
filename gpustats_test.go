package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

// Output of `nvidia-smi pmon -c 1 -s um` on an RTX PRO 6000 Blackwell (nvidia-smi 610.57.04) while
// Pearl mines and vLLM is idle.
const pmonMining = `# gpu         pid   type     sm    mem    enc    dec    jpg    ofa     fb   ccpm    command 
# Idx           #    C/G      %      %      %      %      %      %     MB     MB    name 
    0     792892     C      -      -      -      -      -      -  89204      0    python3        
    0     795524     C     99      0      -      -      -      -    964      0    miner-cuda12   
`

func (m *Metrics) counter(name string, kv ...string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counters[series(name, kv...)]
}

func (m *Metrics) gauge(name string, kv ...string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gauges[series(name, kv...)]
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestParsePmon(t *testing.T) {
	rows, err := parsePmon(pmonMining)
	if err != nil {
		t.Fatal(err)
	}
	want := []procSample{{PID: 792892, SM: 0, FBMiB: 89204}, {PID: 795524, SM: 99, FBMiB: 964}}
	if len(rows) != len(want) || rows[0] != want[0] || rows[1] != want[1] {
		t.Fatalf("got %+v, want %+v", rows, want)
	}

	// An older driver: fewer columns, in the same order by name.
	rows, err = parsePmon("# gpu        pid  type    sm   mem   enc   dec    fb   command\n# Idx          #   C/G     %     %     %     %    MB   name\n    0       4242     C    37    12     -     -   330   miner\n")
	if err != nil || len(rows) != 1 || rows[0] != (procSample{PID: 4242, SM: 37, FBMiB: 330}) {
		t.Fatalf("older layout: %+v %v", rows, err)
	}

	// A GPU with no process on it has one row of dashes.
	rows, err = parsePmon("# gpu         pid   type     sm    mem    enc    dec    jpg    ofa     fb   ccpm    command \n# Idx           #    C/G      %      %      %      %      %      %     MB     MB    name \n    0          -     -      -      -      -      -      -      -      -      -    -              \n")
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty GPU: %+v %v", rows, err)
	}

	for name, out := range map[string]string{
		"no header":    "    0     795524     C     99      0      -      -      -      -    964      0    miner-cuda12\n",
		"empty":        "",
		"no sm column": "# gpu pid type mem fb command\n 0 1 C 0 1 x\n",
		"bad pid":      "# gpu pid type sm\n 0 abc C 5\n",
	} {
		if _, err := parsePmon(out); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestByOwner(t *testing.T) {
	rows, _ := parsePmon(pmonMining)
	rows = append(rows, procSample{PID: 795526, SM: 1, FBMiB: 10}, procSample{PID: 7, SM: 3, FBMiB: 100})
	use := byOwner(rows, map[int]bool{792892: true}, map[int]bool{795350: true, 795524: true, 795526: true})
	if use[procFLOP] != (ownerUse{0, 89204}) || use[procPearl] != (ownerUse{100, 974}) || use[procOther] != (ownerUse{3, 100}) {
		t.Fatalf("got %+v", use)
	}
	// No Pearl container: every owner is still there, at zero.
	use = byOwner(rows[:1], map[int]bool{792892: true}, nil)
	if len(use) != 3 || use[procPearl] != (ownerUse{}) || use[procOther] != (ownerUse{}) {
		t.Fatalf("got %+v", use)
	}
}

func TestGPUStatsIntegrateSamples(t *testing.T) {
	m := NewMetrics()
	s := newGPUStats(m, 5*time.Second, 3*time.Second)
	t0 := time.Unix(1_800_000_000, 0)
	mining := map[string]ownerUse{procFLOP: {0, 89204}, procPearl: {99, 964}, procOther: {}}
	turn := map[string]ownerUse{procFLOP: {80, 89204}, procPearl: {10, 964}, procOther: {}}

	// The first sample has no period to stand for.
	s.recordProcesses(t0, mining)
	s.recordCard(t0, cardLoad{100, 500})
	if v := m.counter("gpu_process_busy_seconds_total", "process", procPearl); v != 0 {
		t.Fatalf("first sample counted %v s", v)
	}
	s.recordProcesses(t0.Add(5*time.Second), mining)
	s.recordCard(t0.Add(5*time.Second), cardLoad{100, 500})
	s.recordProcesses(t0.Add(10*time.Second), turn)
	s.recordCard(t0.Add(10*time.Second), cardLoad{90, 400})
	if v := m.counter("gpu_process_busy_seconds_total", "process", procPearl); !near(v, 0.99*5+0.10*5) {
		t.Fatalf("pearl busy %v s", v)
	}
	if v := m.counter("gpu_process_busy_seconds_total", "process", procFLOP); !near(v, 0.80*5) {
		t.Fatalf("flop busy %v s", v)
	}
	if v := m.counter("gpu_energy_joules_total"); !near(v, 500*5+400*5) {
		t.Fatalf("energy %v J", v)
	}
	if v := m.counter("gpu_active_seconds_total"); !near(v, 5+0.9*5) {
		t.Fatalf("gpu busy %v s", v)
	}
	if v := m.gauge("gpu_process_utilization_percent", "process", procFLOP); v != 80 {
		t.Fatalf("flop gauge %v", v)
	}
	if v := m.gauge("gpu_process_memory_bytes", "process", procPearl); v != 964*1048576 {
		t.Fatalf("pearl memory %v", v)
	}

	// After ten minutes without a sample, the next one stands for three intervals only.
	before := m.counter("gpu_process_busy_seconds_total", "process", procPearl)
	s.recordProcesses(t0.Add(10*time.Minute), mining)
	s.recordCard(t0.Add(10*time.Minute), cardLoad{math.NaN(), 500})
	if v := m.counter("gpu_process_busy_seconds_total", "process", procPearl) - before; !near(v, 0.99*15) {
		t.Fatalf("after a gap pearl got %v s", v)
	}
	// That sample had no activity reading: the counter and the gauge keep what they had.
	if v := m.counter("gpu_active_seconds_total"); !near(v, 5+0.9*5) {
		t.Fatalf("activity counted without a reading: %v s", v)
	}
	if v := m.gauge("gpu_active_percent"); v != 90 {
		t.Fatalf("activity gauge %v", v)
	}
	if p, d := m.counter("gpu_samples_total", "source", "pmon"), m.counter("gpu_samples_total", "source", "dmon"); p != 4 || d != 4 {
		t.Fatalf("samples %v and %v", p, d)
	}
}

func TestMetricsText(t *testing.T) {
	m := NewMetrics()
	m.Inc("flop_requests_total", "path", "/v1/chat/completions", "code", "200")
	m.Add("scheduler_state_seconds_total", 1.5, "state", "PEARL_MINING")
	m.Add("scheduler_state_seconds_total", 0, "state", "FLOP_BUSY")
	m.Set("pearl_running", 1)
	m.Observe("flop_request_duration_seconds", 0.25, "pearl", PearlThrottled)
	m.Observe("flop_request_duration_seconds", 40, "pearl", PearlAbsent)
	m.Observe("admission_wait_seconds", 0.01)
	var b strings.Builder
	m.Write(&b)
	out := b.String()
	for _, want := range []string{
		"# TYPE flop_pearl_scheduler_state_seconds_total counter\nflop_pearl_scheduler_state_seconds_total{state=\"FLOP_BUSY\"} 0\nflop_pearl_scheduler_state_seconds_total{state=\"PEARL_MINING\"} 1.5\n",
		"# TYPE flop_pearl_pearl_running gauge\nflop_pearl_pearl_running 1\n",
		"flop_pearl_flop_requests_total{path=\"/v1/chat/completions\",code=\"200\"} 1\n",
		"flop_pearl_flop_request_duration_seconds_bucket{pearl=\"throttled\",le=\"0.3\"} 1\n",
		"flop_pearl_flop_request_duration_seconds_bucket{pearl=\"throttled\",le=\"0.2\"} 0\n",
		"flop_pearl_flop_request_duration_seconds_bucket{pearl=\"absent\",le=\"+Inf\"} 1\n",
		"flop_pearl_flop_request_duration_seconds_sum{pearl=\"absent\"} 40\n",
		"flop_pearl_flop_request_duration_seconds_count{pearl=\"throttled\"} 1\n",
		"flop_pearl_admission_wait_seconds_bucket{le=\"0.05\"} 1\n",
		"flop_pearl_admission_wait_seconds_sum 0.01\nflop_pearl_admission_wait_seconds_count 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if n := strings.Count(out, "# TYPE flop_pearl_flop_request_duration_seconds histogram"); n != 1 {
		t.Errorf("want one TYPE line for the labelled histogram, got %d", n)
	}
}

func TestParseDmon(t *testing.T) {
	// The same card, Pearl mining: the activity appears on the third row.
	load, err := parseDmon("# gpu    pwr  gtemp  mtemp      gract \n# Idx      W      C      C      GPM:% \n    0    535     81      -          - \n    0    533     81      -          - \n    0    535     81      -         99 \n")
	if err != nil || load.ActivePct != 99 || !near(load.Watts, 1603.0/3) {
		t.Fatalf("mining: %+v %v", load, err)
	}
	// Idle, where utilization.gpu read 100%.
	load, err = parseDmon("# gpu    pwr  gtemp  mtemp      gract \n# Idx      W      C      C      GPM:% \n    0    101     47      -          - \n    0    101     47      -          0 \n    0    101     47      -          0 \n")
	if err != nil || load.ActivePct != 0 || load.Watts != 101 {
		t.Fatalf("idle: %+v %v", load, err)
	}
	// No value yet, or a card without the counter: power only.
	load, err = parseDmon("# gpu    pwr  gtemp  mtemp      gract \n# Idx      W      C      C      GPM:% \n    0      5     24      -          - \n")
	if err != nil || !math.IsNaN(load.ActivePct) || load.Watts != 5 {
		t.Fatalf("no activity: %+v %v", load, err)
	}
	load, err = parseDmon("# gpu    pwr  gtemp  mtemp \n# Idx      W      C      C \n    0     60     40      - \n")
	if err != nil || !math.IsNaN(load.ActivePct) || load.Watts != 60 {
		t.Fatalf("no gract column: %+v %v", load, err)
	}
	// A garbage reading of the counter is left out, in one row or in all of them, and never
	// reaches the counter.
	load, err = parseDmon("# gpu    pwr  gtemp  mtemp      gract \n# Idx      W      C      C      GPM:% \n    0    535     81      -          - \n    0    533     81      - -2147483648 \n    0    535     81      -         99 \n")
	if err != nil || load.ActivePct != 99 || !near(load.Watts, 1603.0/3) {
		t.Fatalf("one garbage row: %+v %v", load, err)
	}
	load, err = parseDmon("# gpu    pwr  gtemp  mtemp      gract \n# Idx      W      C      C      GPM:% \n    0    535     81      -          - \n    0    533     81      - -2147483648 \n    0    535     81      - -2019021746 \n")
	if err != nil || !math.IsNaN(load.ActivePct) || !near(load.Watts, 1603.0/3) {
		t.Fatalf("only garbage rows: %+v %v", load, err)
	}
	for name, out := range map[string]string{"empty": "", "no rows": "# gpu    pwr  gract \n", "no power": "# gpu    pwr  gract \n    0      -      5 \n"} {
		if _, err := parseDmon(out); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPIDOwnersStale(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	rows := []procSample{{PID: 10}, {PID: 20}}
	var p pidOwners
	if !p.stale(t0, 30*time.Second, rows) {
		t.Fatal("an empty cache is stale")
	}
	p = pidOwners{flop: map[int]bool{10: true}, pearl: map[int]bool{20: true}, at: t0}
	if p.stale(t0.Add(29*time.Second), 30*time.Second, rows) {
		t.Fatal("known PIDs within the ttl must not ask Docker")
	}
	if !p.stale(t0.Add(30*time.Second), 30*time.Second, rows) {
		t.Fatal("stale after the ttl")
	}
	// A restarted Pearl has a new PID.
	if !p.stale(t0.Add(time.Second), 30*time.Second, []procSample{{PID: 10}, {PID: 21}}) {
		t.Fatal("an unknown PID must ask Docker")
	}
	// Pearl gone from the GPU is not a reason to ask: its row is simply absent.
	if p.stale(t0.Add(time.Second), 30*time.Second, []procSample{{PID: 10}}) {
		t.Fatal("a missing PID must not ask Docker")
	}
}

func TestSampleClocksAreIndependent(t *testing.T) {
	m := NewMetrics()
	s := newGPUStats(m, time.Second, 5*time.Second)
	t0 := time.Unix(1_800_000_000, 0)
	turn := map[string]ownerUse{procFLOP: {80, 0}, procPearl: {}, procOther: {}}
	s.recordCard(t0, cardLoad{100, 500})
	for i := 0; i <= 7; i++ {
		s.recordProcesses(t0.Add(time.Duration(i)*time.Second), turn)
	}
	s.recordCard(t0.Add(7*time.Second), cardLoad{100, 500})
	if v := m.counter("gpu_process_busy_seconds_total", "process", procFLOP); !near(v, 0.8*7) {
		t.Fatalf("flop busy %v s", v)
	}
	if v := m.counter("gpu_energy_joules_total"); !near(v, 500*7) {
		t.Fatalf("energy %v J", v)
	}
	// A stalled per-process sampler: one reading stands for 5 s at most at a 1 s interval.
	s.recordProcesses(t0.Add(time.Minute), turn)
	if v := m.counter("gpu_process_busy_seconds_total", "process", procFLOP); !near(v, 0.8*7+0.8*5) {
		t.Fatalf("flop busy after a gap %v s", v)
	}
}
