package main

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// GPU use per process, for the operator's charts. Utilization says nothing about work that has
// not started yet, and a failing sample must not stop Pearl, so this is a loop of its own and
// not part of FastHealth. One figure does reach the state machine, and only to stop Pearl:
// the backend's own activity, see Scheduler.NoteBackendActivity.

// procSample is one row of `nvidia-smi pmon`.
type procSample struct {
	PID   int
	SM    float64 // share of the sample period with a kernel of this process on the GPU, percent
	FBMiB float64 // framebuffer memory
}

// parsePmon reads `nvidia-smi pmon -c 1 -s um`. The columns differ between driver versions,
// so they are found by the names in the header. A "-" (no activity in the period, or not
// reported) counts as 0.
func parsePmon(out string) ([]procSample, error) {
	col := map[string]int{}
	var rows []procSample
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if f[0] == "#" {
			if len(f) > 1 && f[1] == "gpu" {
				for i, name := range f[1:] {
					col[name] = i
				}
			}
			continue
		}
		pidCol, okPID := col["pid"]
		smCol, okSM := col["sm"]
		if !okPID || !okSM {
			return nil, fmt.Errorf("nvidia-smi pmon: no pid or sm column in the header")
		}
		if len(f) <= pidCol || len(f) <= smCol {
			return nil, fmt.Errorf("nvidia-smi pmon: short row %q", strings.TrimSpace(line))
		}
		if f[pidCol] == "-" {
			continue // the row of a GPU with no process on it
		}
		pid, err := strconv.Atoi(f[pidCol])
		if err != nil {
			return nil, fmt.Errorf("nvidia-smi pmon: pid %q", f[pidCol])
		}
		num := func(i int, ok bool) float64 {
			if !ok || i >= len(f) {
				return 0
			}
			v, _ := strconv.ParseFloat(f[i], 64) // "-" and anything unparseable: 0
			return v
		}
		fbCol, okFB := col["fb"]
		rows = append(rows, procSample{PID: pid, SM: num(smCol, true), FBMiB: num(fbCol, okFB)})
	}
	if len(col) == 0 {
		return nil, fmt.Errorf("nvidia-smi pmon: no header in the output")
	}
	return rows, nil
}

// Processes returns one row per process on the GPU. The call takes about 0.1 s.
func (g *nvidiaGPU) Processes(ctx context.Context) ([]procSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "pmon", "-c", "1", "-s", "um", "-i", g.uuid).Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi pmon: %w", err)
	}
	return parsePmon(string(out))
}

// cardLoad is the whole card over the sample.
type cardLoad struct {
	ActivePct float64 // share of time the compute engine was active, percent; NaN when the card has no such counter
	Watts     float64
}

// parseDmon reads `nvidia-smi dmon -s p --gpm-metrics 1`: one row per second with the power
// draw and "gract", the graphics (compute) engine activity from the GPU's hardware performance
// counters (GPM). The first rows have "-" for gract, which needs two readings. The rows that
// have a value are averaged.
//
// gract is used instead of utilization.gpu because the driver's classic figure cannot be
// trusted on Blackwell cards: it stays at 100% after a process on the GPU ends abnormally
// (NVIDIA bug 5446845), which is how the scheduler ends Pearl. Measured on an RTX PRO 6000
// Blackwell, idle after a kill: utilization.gpu 100%, gract 0.
func parseDmon(out string) (cardLoad, error) {
	col := map[string]int{}
	var watts, active float64
	var nWatts, nActive int
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if f[0] == "#" {
			if len(f) > 1 && f[1] == "gpu" {
				for i, name := range f[1:] {
					col[name] = i
				}
			}
			continue
		}
		if i, ok := col["pwr"]; ok && i < len(f) {
			if v, err := strconv.ParseFloat(f[i], 64); err == nil {
				watts += v
				nWatts++
			}
		}
		if i, ok := col["gract"]; ok && i < len(f) {
			// The counter sometimes reads garbage: about -2147483648 in one row or in both,
			// 19 times in four days on an RTX PRO 6000 Blackwell. One such row took 73 million
			// seconds off gpu_active_seconds_total, and VictoriaMetrics then reads the drop as
			// a counter reset and returns a rate of 0 for the rest of the query range. A row
			// outside 0..100 is left out; with no row left the sample has no activity at all.
			if v, err := strconv.ParseFloat(f[i], 64); err == nil && v >= 0 && v <= 100 {
				active += v
				nActive++
			}
		}
	}
	if nWatts == 0 {
		return cardLoad{}, fmt.Errorf("nvidia-smi dmon: no power reading in the output")
	}
	load := cardLoad{ActivePct: math.NaN(), Watts: watts / float64(nWatts)}
	if nActive > 0 {
		load.ActivePct = active / float64(nActive)
	}
	return load, nil
}

// Load reads the whole card. The call takes about 2 s: three rows, one second apart.
func (g *nvidiaGPU) Load(ctx context.Context) (cardLoad, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "dmon", "-i", g.uuid, "-c", "3", "-s", "p", "--gpm-metrics", "1").Output()
	if err != nil {
		return cardLoad{}, fmt.Errorf("nvidia-smi dmon: %w", err)
	}
	return parseDmon(string(out))
}

// The owners a GPU process is charted under.
const (
	procFLOP  = "flop"  // the FLOP backend container
	procPearl = "pearl" // the Pearl container
	procOther = "other" // anything else: nothing should be here
)

var procOwners = []string{procFLOP, procPearl, procOther}

type ownerUse struct{ sm, fbMiB float64 }

// byOwner sums the rows per owner. Every owner is in the result, so a process that has gone
// reads 0 rather than keeping its last value.
func byOwner(rows []procSample, flop, pearl map[int]bool) map[string]ownerUse {
	use := map[string]ownerUse{}
	for _, o := range procOwners {
		use[o] = ownerUse{}
	}
	for _, r := range rows {
		owner := procOther
		switch {
		case flop[r.PID]:
			owner = procFLOP
		case pearl[r.PID]:
			owner = procPearl
		}
		u := use[owner]
		u.sm += r.SM
		u.fbMiB += r.FBMiB
		use[owner] = u
	}
	return use
}

// gpuStats turns samples into metrics. The gauges are the last sample. The counters integrate
// the samples over time, so a rate over them is the average over any window, whatever the
// scrape interval: a FLOP turn is shorter than a scrape interval and a sampled gauge misses it.
//
// The processes and the whole card are sampled by two loops, because the card's reading takes
// 2 s and the per-process one 0.1 s: tied together they gave one sample in 7 s, and a turn of
// 0.6 s was booked as 2 s of FLOP or not at all.
type gpuStats struct {
	m        *Metrics
	procs    sampleClock
	card     sampleClock
	owners   pidOwners
	ownerTTL time.Duration
	// onFLOP gets the backend's share of GPU time in each sample, in percent. This is the one
	// place a sample reaches the state machine: see Scheduler.NoteBackendActivity.
	onFLOP func(pct float64)
}

// sampleClock gives the time a sample stands for: the time since the one before, but maxGap
// at most, so that after failed samples or a stalled nvidia-smi the gap is left out of the
// counters rather than booked on one reading.
type sampleClock struct {
	maxGap time.Duration
	last   time.Time
}

func (c *sampleClock) step(now time.Time) float64 {
	dt := 0.0
	if !c.last.IsZero() && now.After(c.last) {
		dt = min(now.Sub(c.last), c.maxGap).Seconds()
	}
	c.last = now
	return dt
}

// pidOwners is the PIDs of the two containers, kept between samples: asking Docker costs
// about as much as the sample itself.
type pidOwners struct {
	flop, pearl map[int]bool
	at          time.Time
}

// stale says whether Docker has to be asked again: after ttl, and at once when the GPU has a
// process of neither container, which is what a restarted Pearl or backend looks like.
func (p *pidOwners) stale(now time.Time, ttl time.Duration, rows []procSample) bool {
	if p.at.IsZero() || now.Sub(p.at) >= ttl {
		return true
	}
	for _, r := range rows {
		if !p.flop[r.PID] && !p.pearl[r.PID] {
			return true
		}
	}
	return false
}

// cardSampleTime is how long one reading of the whole card takes (nvidia-smi dmon -c 3).
const cardSampleTime = 2 * time.Second

func newGPUStats(m *Metrics, procInterval, cardInterval time.Duration) *gpuStats {
	for _, o := range procOwners {
		m.Add("gpu_process_busy_seconds_total", 0, "process", o)
	}
	m.Add("gpu_active_seconds_total", 0)
	m.Add("gpu_energy_joules_total", 0)
	return &gpuStats{m: m, ownerTTL: 30 * time.Second,
		procs: sampleClock{maxGap: max(3*procInterval, 5*time.Second)},
		card:  sampleClock{maxGap: 3 * (cardInterval + cardSampleTime)}}
}

// recordProcesses takes one per-process sample.
func (s *gpuStats) recordProcesses(now time.Time, use map[string]ownerUse) {
	dt := s.procs.step(now)
	for owner, u := range use {
		s.m.Set("gpu_process_utilization_percent", u.sm, "process", owner)
		s.m.Set("gpu_process_memory_bytes", u.fbMiB*1048576, "process", owner)
		s.m.Add("gpu_process_busy_seconds_total", u.sm/100*dt, "process", owner)
	}
	s.m.Inc("gpu_samples_total", "source", "pmon")
}

// recordCard takes one sample of the whole card.
func (s *gpuStats) recordCard(now time.Time, load cardLoad) {
	dt := s.card.step(now)
	// A card without the hardware counter (older than Hopper) gets no activity series at all,
	// rather than the driver's figure under the same name.
	if !math.IsNaN(load.ActivePct) {
		s.m.Set("gpu_active_percent", load.ActivePct)
		s.m.Add("gpu_active_seconds_total", load.ActivePct/100*dt)
	}
	s.m.Set("gpu_power_watts", load.Watts)
	s.m.Add("gpu_energy_joules_total", load.Watts*dt)
	s.m.Inc("gpu_samples_total", "source", "dmon")
}

func (s *gpuStats) fail(source string, err error) error {
	s.m.Inc("gpu_sample_errors_total", "source", source)
	return fmt.Errorf("%s: %w", source, err)
}

// sampleProcesses takes one per-process sample. A source that fails drops the sample and is
// counted: a sample without its owners would book Pearl's time under "other".
func sampleProcesses(ctx context.Context, g *nvidiaGPU, pearlContainer string, s *gpuStats) error {
	rows, err := g.Processes(ctx)
	if err != nil {
		return s.fail("pmon", err)
	}
	now := time.Now()
	if s.owners.stale(now, s.ownerTTL, rows) {
		flop, err := g.d.pids(ctx, g.backend)
		if err != nil {
			return s.fail("docker", err)
		}
		// No Pearl container is the normal case while FLOP is busy in kill mode or Pearl is off.
		pearl := map[int]bool{}
		if ci, ierr := g.d.inspect(ctx, pearlContainer); ierr != nil {
			return s.fail("docker", ierr)
		} else if ci != nil && ci.State.Running {
			if pearl, err = g.d.pids(ctx, pearlContainer); err != nil {
				return s.fail("docker", err)
			}
		}
		s.owners = pidOwners{flop: flop, pearl: pearl, at: now}
	}
	use := byOwner(rows, s.owners.flop, s.owners.pearl)
	s.recordProcesses(now, use)
	if s.onFLOP != nil {
		s.onFLOP(use[procFLOP].sm)
	}
	return nil
}

// sampleCard takes one sample of the whole card.
func sampleCard(ctx context.Context, g *nvidiaGPU, s *gpuStats) error {
	load, err := g.Load(ctx)
	if err != nil {
		return s.fail("dmon", err)
	}
	s.recordCard(time.Now(), load)
	return nil
}
