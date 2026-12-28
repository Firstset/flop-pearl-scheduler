// flop-pearl-scheduler lets a Pearl miner use the GPU of a FLOP miner while FLOP is idle.
//
// It sits between the FLOP worker and its inference backend as a reverse proxy, so it sees
// every GPU request before the backend does, and it owns the Pearl miner container: Pearl is
// killed and verified gone before a FLOP request is forwarded, and started again only after
// FLOP has been idle for a cooldown and every safety gate passes. With preemption: throttle
// Pearl is frozen instead of killed, and thawed for a short slice once per period while FLOP
// is busy, so it keeps its process and VRAM and mines at a fraction of its hashrate.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Mode         string `yaml:"mode"` // dry_run | enabled
	PearlEnabled *bool  `yaml:"pearl_enabled"`
	Listen       string `yaml:"listen"`       // proxy address the FLOP worker calls
	AdminListen  string `yaml:"admin_listen"` // metrics, health, kill switch
	// MetricsListen serves /metrics and nothing else; optional. It is the address to hand to
	// a scraper on another host: whoever reaches admin_listen can switch Pearl off.
	MetricsListen string `yaml:"metrics_listen"`
	LockFile      string `yaml:"lock_file"`
	// StateFile keeps a fault and the operator's kill switch across restarts. "": nothing is kept.
	StateFile    string `yaml:"state_file"`
	DockerSocket string `yaml:"docker_socket"`
	GPUUUID      string `yaml:"gpu_uuid"`
	FLOP         struct {
		BackendContainer     string   `yaml:"backend_container"`
		BackendPort          int      `yaml:"backend_port"`
		InferenceKeyFile     string   `yaml:"inference_key_file"`
		WorkerDiagnosticsURL string   `yaml:"worker_diagnostics_url"` // liveness: answers without the chain
		WorkerInfoURL        string   `yaml:"worker_info_url"`        // readiness, reported as a metric only; optional
		WorkerTokenFile      string   `yaml:"worker_token_file"`
		RequireWorkerAlive   bool     `yaml:"require_worker_alive"`
		PassthroughGET       []string `yaml:"passthrough_get"` // GET paths that are not GPU work
		MinFreeVRAMMiB       int      `yaml:"min_free_vram_mib"`
		// FollowBackendPort closes the proxy's listener while the backend's port refuses
		// connections. The worker's GPU measurement depends on it.
		FollowBackendPort bool `yaml:"follow_backend_port"`
	} `yaml:"flop"`
	Pearl struct {
		Image         string `yaml:"image"`
		ContainerName string `yaml:"container_name"`
		Pool          string `yaml:"pool"`
		Address       string `yaml:"address"`
		Worker        string `yaml:"worker"`
		// Appended to the miner's command line, e.g. a smaller workload shape for a
		// card the FLOP backend leaves little VRAM on.
		ExtraArgs []string `yaml:"extra_args"`
	} `yaml:"pearl"`
	Scheduling struct {
		IdleCooldown      time.Duration `yaml:"idle_cooldown"`
		PreemptionTimeout time.Duration `yaml:"preemption_timeout"`
		ReleaseDeadline   time.Duration `yaml:"release_deadline"`
		CancelHold        time.Duration `yaml:"cancel_hold"`
		StartTimeout      time.Duration `yaml:"start_timeout"`
		StartBackoff      time.Duration `yaml:"start_backoff"`
		MaxStartAttempts  int           `yaml:"max_start_attempts"`
		FastInterval      time.Duration `yaml:"fast_health_interval"`
		SlowInterval      time.Duration `yaml:"slow_health_interval"`
		// GPUSampleInterval is how often GPU use per process is read for the metrics; 0: never.
		GPUSampleInterval time.Duration `yaml:"gpu_sample_interval"`
		// GPUCardInterval is the pause between two readings of the whole card (power, activity),
		// each of which takes 2 s; 0: never.
		GPUCardInterval time.Duration `yaml:"gpu_card_interval"`
		// GPUProcessInterval is how often the processes on the GPU are listed, to see GPU
		// work that does not pass the proxy.
		GPUProcessInterval time.Duration `yaml:"gpu_process_interval"`
		// ForeignWorkHold is how long such work is taken to last after its process has gone.
		ForeignWorkHold time.Duration `yaml:"foreign_work_hold"`
		// OutsideWorkPct: backend GPU activity, in percent, that counts as work when no request
		// is in the proxy. 0 switches the check off.
		OutsideWorkPct float64 `yaml:"outside_work_pct"`
		// Preemption is what a FLOP request does to a mining Pearl: kill | throttle.
		Preemption          string        `yaml:"preemption"`
		ThrottlePeriod      time.Duration `yaml:"throttle_period"`
		ThrottleOn          time.Duration `yaml:"throttle_on"` // 0: frozen for as long as FLOP is busy
		ThrottleResumeAfter time.Duration `yaml:"throttle_resume_after"`
	} `yaml:"scheduling"`
}

// instanceLock holds the flock for the life of the process.
var instanceLock *os.File

// version is set at build time: -ldflags "-X main.version=...".
var version = "dev"

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{}
	c.Mode, c.AdminListen, c.DockerSocket, c.LockFile = "dry_run", "127.0.0.1:9469", "/var/run/docker.sock", "/run/flop-pearl-scheduler.lock"
	c.FLOP.BackendPort, c.FLOP.RequireWorkerAlive, c.FLOP.PassthroughGET, c.FLOP.MinFreeVRAMMiB = 8000, true, []string{"/health"}, 600
	c.StateFile, c.FLOP.FollowBackendPort = "/var/lib/flop-pearl-scheduler/state.json", true
	s := &c.Scheduling
	s.IdleCooldown, s.PreemptionTimeout, s.ReleaseDeadline, s.CancelHold = 120*time.Second, 2*time.Second, 15*time.Second, 120*time.Second
	s.StartTimeout, s.StartBackoff, s.MaxStartAttempts, s.FastInterval, s.SlowInterval = 30*time.Second, 30*time.Second, 3, 2*time.Second, 15*time.Second
	s.Preemption, s.ThrottlePeriod, s.ThrottleOn, s.ThrottleResumeAfter = "kill", 5*time.Second, 100*time.Millisecond, 5*time.Second
	s.GPUSampleInterval, s.GPUCardInterval = time.Second, 5*time.Second
	s.ForeignWorkHold, s.OutsideWorkPct = 30*time.Second, 10
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, err
	}
	for name, v := range map[string]string{"listen": c.Listen, "gpu_uuid": c.GPUUUID, "flop.backend_container": c.FLOP.BackendContainer,
		"flop.inference_key_file": c.FLOP.InferenceKeyFile, "flop.worker_diagnostics_url": c.FLOP.WorkerDiagnosticsURL, "flop.worker_token_file": c.FLOP.WorkerTokenFile,
		"pearl.image": c.Pearl.Image, "pearl.container_name": c.Pearl.ContainerName, "pearl.pool": c.Pearl.Pool, "pearl.address": c.Pearl.Address, "pearl.worker": c.Pearl.Worker} {
		if v == "" {
			return nil, fmt.Errorf("config: %s is required", name)
		}
	}
	if c.Mode != "dry_run" && c.Mode != "enabled" {
		return nil, fmt.Errorf("config: mode must be dry_run or enabled")
	}
	if s.Preemption != "kill" && s.Preemption != "throttle" {
		return nil, fmt.Errorf("config: scheduling.preemption must be kill or throttle")
	}
	if s.GPUSampleInterval < 0 || s.GPUCardInterval < 0 {
		return nil, fmt.Errorf("config: scheduling.gpu_sample_interval and gpu_card_interval may not be negative")
	}
	if s.GPUProcessInterval == 0 {
		// Not set: a file written before this key existed must still load, whatever its
		// fast_health_interval is.
		s.GPUProcessInterval = min(time.Second, s.FastInterval)
	}
	if s.GPUProcessInterval <= 0 || s.GPUProcessInterval > s.FastInterval {
		return nil, fmt.Errorf("config: scheduling.gpu_process_interval must be positive and no longer than fast_health_interval")
	}
	if s.ForeignWorkHold < 0 || s.OutsideWorkPct < 0 || s.OutsideWorkPct > 100 {
		return nil, fmt.Errorf("config: scheduling.foreign_work_hold may not be negative, and outside_work_pct is a percentage")
	}
	if err := (Throttling{Period: s.ThrottlePeriod, On: s.ThrottleOn, ResumeAfter: s.ThrottleResumeAfter}).validate(); err != nil {
		return nil, fmt.Errorf("config: scheduling.%w", err)
	}
	return c, nil
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), err
}

func getJSON(ctx context.Context, url, bearer string, timeout time.Duration, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// gpuRenewal is the worker's own account of its GPU measurements, in its diagnostics answer
// since worker 0.1.8xx. A worker that does not report it reads as all false.
type gpuRenewal struct {
	Due           bool `json:"due"`
	Draining      bool `json:"draining"`
	Postponements int  `json:"postponements"`
}

// workerStatus asks the worker's diagnostics endpoint, which answers from memory. Anything but
// a 200 with the expected schema is "unknown": a worker version that drops the endpoint must
// fail closed rather than pass.
func workerStatus(ctx context.Context, url, token string, timeout time.Duration) (gpuRenewal, error) {
	var body struct {
		Schema     string     `json:"schema"`
		GPURenewal gpuRenewal `json:"gpuRenewal"`
	}
	if err := getJSON(ctx, url, token, timeout, &body); err != nil {
		return gpuRenewal{}, err
	}
	if !strings.HasPrefix(body.Schema, "flop.session-diagnostics.") {
		return gpuRenewal{}, fmt.Errorf("%s: unexpected schema %q", url, body.Schema)
	}
	return body.GPURenewal, nil
}

func main() {
	cfgPath := flag.String("config", "/etc/flop-pearl-scheduler/config.yaml", "config file")
	checkOnly := flag.Bool("check-config", false, "load the config file, report an error and exit; touches nothing else")
	removePearl := flag.Bool("remove-pearl", false, "remove the Pearl container named in the config file and exit; for a supervisor to run after the scheduler has ended")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Error("config", "err", err.Error())
		os.Exit(2)
	}
	if *checkOnly {
		// Before the lock and before any Docker call: a second instance that gets as far as
		// its shutdown path removes the running one's Pearl container.
		return
	}
	if *removePearl {
		// What a supervisor runs after the scheduler has ended, however it ended: Pearl must not
		// stay on the GPU with nothing guarding FLOP's requests. No lock: the scheduler is gone.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := (&pearlContainer{d: newDockerAPI(cfg.DockerSocket), name: cfg.Pearl.ContainerName}).Remove(ctx); err != nil {
			log.Error("remove Pearl", "container", cfg.Pearl.ContainerName, "err", err.Error())
			os.Exit(1)
		}
		return
	}

	// One scheduler per GPU. The file is kept in a package variable: a local one is
	// unreachable after the flock, the garbage collector closes it, and the lock is gone.
	_ = os.MkdirAll(filepath.Dir(cfg.LockFile), 0o755)
	lock, err := os.OpenFile(cfg.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		instanceLock = lock
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		log.Error("another scheduler holds the lock", "file", cfg.LockFile, "err", err.Error())
		os.Exit(2)
	}

	docker := newDockerAPI(cfg.DockerSocket)
	gpu := &nvidiaGPU{d: docker, uuid: cfg.GPUUUID, backend: cfg.FLOP.BackendContainer, pearl: cfg.Pearl.ContainerName}
	pearl := &pearlContainer{d: docker, name: cfg.Pearl.ContainerName, image: cfg.Pearl.Image, gpuUUID: cfg.GPUUUID,
		cmd: append([]string{"--proxy", cfg.Pearl.Pool, "--address", cfg.Pearl.Address, "--worker", cfg.Pearl.Worker}, cfg.Pearl.ExtraArgs...)}
	m := NewMetrics()
	s := cfg.Scheduling
	o := NewScheduler(Settings{
		DryRun: cfg.Mode == "dry_run", IdleCooldown: s.IdleCooldown, PreemptionTimeout: s.PreemptionTimeout, ReleaseDeadline: s.ReleaseDeadline,
		CancelHold: s.CancelHold, StartTimeout: s.StartTimeout, StartBackoff: s.StartBackoff, MaxStartAttempts: s.MaxStartAttempts,
		FastStaleAfter: 5 * s.FastInterval, SlowStaleAfter: 4 * s.SlowInterval,
		RequireWorkerAlive: cfg.FLOP.RequireWorkerAlive, MinFreeMiB: cfg.FLOP.MinFreeVRAMMiB,
		Throttle: s.Preemption == "throttle", ThrottlePeriod: s.ThrottlePeriod, ThrottleOn: s.ThrottleOn, ThrottleResumeAfter: s.ThrottleResumeAfter,
		ForeignHold: s.ForeignWorkHold, OutsideWorkPct: s.OutsideWorkPct, OutsideWorkSamples: 5,
	}, pearl, gpu, log, m)
	if cfg.PearlEnabled != nil {
		o.SetEnabled(*cfg.PearlEnabled)
	}
	if cfg.StateFile != "" {
		o.Persist(loadState(cfg.StateFile), func(st SavedState) error { return saveState(cfg.StateFile, st) })
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The backend's address: its container IP, re-read on every fast health pass.
	var backendURL atomic.Pointer[url.URL]
	errNoBackend := errors.New("backend container is not running")
	resolveBackend := func(ctx context.Context) error {
		ci, err := docker.inspect(ctx, cfg.FLOP.BackendContainer)
		if err != nil {
			return err
		}
		if ci == nil || !ci.State.Running {
			return errNoBackend
		}
		for _, n := range ci.NetworkSettings.Networks {
			if n.IPAddress != "" {
				backendURL.Store(&url.URL{Scheme: "http", Host: fmt.Sprintf("%s:%d", n.IPAddress, cfg.FLOP.BackendPort)})
				return nil
			}
		}
		return errors.New("backend container has no address")
	}
	// What the worker would find at the backend's own address: see gate.go.
	backendAccepting := func(ctx context.Context) (accepting, known bool) {
		if !cfg.FLOP.FollowBackendPort {
			return true, true
		}
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		switch err := resolveBackend(c); {
		case errors.Is(err, errNoBackend):
			return false, true
		case err != nil:
			return false, false
		}
		return portAccepting(c, backendURL.Load()), true
	}
	procs := func() {
		c, cancel := context.WithTimeout(ctx, 2*s.FastInterval)
		defer cancel()
		p, err := gpu.Procs(c)
		if err != nil {
			m.Inc("gpu_process_list_errors_total")
		}
		o.SetProcs(ProcsHealth{At: time.Now(), OK: err == nil, Other: p.Other})
	}

	fast := func() {
		c, cancel := context.WithTimeout(ctx, 2*s.FastInterval)
		defer cancel()
		h := FastHealth{At: time.Now()}
		running, derr := pearl.Running(c)
		if derr == nil {
			derr = resolveBackend(c)
		}
		h.DockerOK, h.PearlRunning = derr == nil, running
		used, total, gerr := gpu.Memory(c)
		h.GPUOK, h.FreeMiB = gerr == nil, total-used
		if derr != nil || gerr != nil {
			log.Warn("local telemetry", "docker_err", errString(derr), "gpu_err", errString(gerr))
		}
		m.Set("pearl_running", b2f(running))
		m.Set("gpu_memory_used_bytes", float64(used)*1048576)
		o.SetFast(h)
	}
	slow := func() {
		h := SlowHealth{At: time.Now()}
		var detail []string
		if key, err := readSecret(cfg.FLOP.InferenceKeyFile); err != nil {
			detail = append(detail, err.Error())
		} else if u := backendURL.Load(); u == nil {
			detail = append(detail, "backend address unknown")
		} else {
			var body struct {
				OK bool `json:"ok"`
			}
			if err := getJSON(ctx, u.String()+"/health", key, 5*time.Second, &body); err != nil {
				detail = append(detail, err.Error())
			}
			h.BackendOK = body.OK
		}
		if tok, err := readSecret(cfg.FLOP.WorkerTokenFile); err != nil {
			detail = append(detail, err.Error())
		} else if r, err := workerStatus(ctx, cfg.FLOP.WorkerDiagnosticsURL, tok, 5*time.Second); err != nil {
			detail = append(detail, err.Error())
		} else {
			h.WorkerAlive = true
			h.RenewalDue, h.RenewalDraining, h.RenewalPostponements = r.Due, r.Draining, r.Postponements
		}
		m.Set("flop_gpu_renewal_due", b2f(h.RenewalDue))
		m.Set("flop_gpu_renewal_draining", b2f(h.RenewalDraining))
		m.Set("flop_gpu_renewal_postponements", float64(h.RenewalPostponements))
		h.Detail = strings.Join(detail, "; ")
		if h.Detail != "" || !h.BackendOK || !h.WorkerAlive {
			log.Warn("flop health", "backend_ok", h.BackendOK, "worker_alive", h.WorkerAlive, "detail", h.Detail)
		}
		m.Set("flop_backend_ready", b2f(h.BackendOK))
		m.Set("flop_worker_alive", b2f(h.WorkerAlive))
		o.SetSlow(h)
	}
	// The worker's readiness waits on its chain connection and can take 30 s to answer. It is
	// a metric for the operator and never a gate, and it runs in its own loop so that it cannot
	// delay the checks above.
	workerReady := func() {
		var body struct {
			Ready bool `json:"is_ready"`
		}
		tok, err := readSecret(cfg.FLOP.WorkerTokenFile)
		if err == nil {
			err = getJSON(ctx, cfg.FLOP.WorkerInfoURL, tok, 30*time.Second, &body)
		}
		m.Set("flop_worker_ready", b2f(err == nil && body.Ready))
		if err != nil {
			m.Inc("flop_worker_ready_check_errors_total")
		}
	}
	every := func(d time.Duration, f func()) {
		go func() {
			for {
				f()
				select {
				case <-ctx.Done():
					return
				case <-time.After(d):
				}
			}
		}()
	}
	fast() // the proxy needs the backend address before it listens
	if backendURL.Load() == nil {
		// At boot Docker may not have the backend up yet. Exit and let systemd retry: the
		// worker cannot do GPU work without the backend either.
		log.Error("backend address unknown at start", "container", cfg.FLOP.BackendContainer)
		os.Exit(1)
	}
	every(s.FastInterval, fast)
	every(s.GPUProcessInterval, procs)
	every(s.SlowInterval, slow)
	if cfg.FLOP.WorkerInfoURL != "" {
		every(s.SlowInterval, workerReady)
	}
	every(500*time.Millisecond, o.Tick)
	if s.GPUSampleInterval > 0 || s.GPUCardInterval > 0 {
		stats := newGPUStats(m, s.GPUSampleInterval, s.GPUCardInterval)
		stats.onFLOP = o.NoteBackendActivity
		// One line when a sampler starts failing and one when it works again, not one per sample.
		reporter := func(what string, sample func(context.Context) error) func() {
			failing := false
			return func() {
				c, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				err := sample(c)
				if err != nil && !failing {
					log.Warn("gpu sampling failing", "what", what, "err", err.Error())
				} else if err == nil && failing {
					log.Info("gpu sampling works again", "what", what)
				}
				failing = err != nil
			}
		}
		if s.GPUSampleInterval > 0 {
			// On a ticker, not with every(): the interval is from start to start, so the
			// 0.1 s a sample takes does not stretch it.
			sample := reporter("processes", func(c context.Context) error {
				return sampleProcesses(c, gpu, cfg.Pearl.ContainerName, stats)
			})
			go func() {
				t := time.NewTicker(s.GPUSampleInterval)
				defer t.Stop()
				for {
					sample()
					select {
					case <-ctx.Done():
						return
					case <-t.C:
					}
				}
			}()
		}
		if s.GPUCardInterval > 0 {
			every(s.GPUCardInterval, reporter("card", func(c context.Context) error { return sampleCard(c, gpu, stats) }))
		}
	}

	proxySrv := &http.Server{Addr: cfg.Listen, Handler: newProxyHandler(backendURL.Load, cfg.FLOP.PassthroughGET, o, m, log)}

	admin := http.NewServeMux()
	admin.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { m.Write(w) })
	admin.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	admin.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		snap := o.Snapshot()
		w.Header().Set("Content-Type", "application/json")
		if snap.State == StateUnknown || snap.State == StateFault {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(snap)
	})
	admin.HandleFunc("/admin/pearl", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST ?enabled=true|false", http.StatusMethodNotAllowed)
			return
		}
		o.Switch(r.URL.Query().Get("enabled") == "true")
		_ = json.NewEncoder(w).Encode(o.Snapshot())
	})
	admin.HandleFunc("/admin/clear-fault", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		o.ClearFault()
		_ = json.NewEncoder(w).Encode(o.Snapshot())
	})
	admin.HandleFunc("/admin/throttle", throttleHandler(o, *cfgPath))
	adminSrv := &http.Server{Addr: cfg.AdminListen, Handler: admin}

	errc := make(chan error, 3)
	gate := &listenGate{addr: cfg.Listen, srv: proxySrv, accepting: backendAccepting, log: log, m: m, errc: errc}
	listening := gate.sync(ctx)
	every(500*time.Millisecond, func() { gate.sync(ctx) })
	go func() { errc <- adminSrv.ListenAndServe() }()
	var metricsSrv *http.Server
	if cfg.MetricsListen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { m.Write(w) })
		metricsSrv = &http.Server{Addr: cfg.MetricsListen, Handler: mux}
		go func() { errc <- metricsSrv.ListenAndServe() }()
	}
	log.Info("started", "version", version, "mode", cfg.Mode, "preemption", s.Preemption, "proxy", cfg.Listen, "admin", cfg.AdminListen, "metrics", cfg.MetricsListen, "backend", backendURL.Load().String(),
		"proxy_listening", listening, "state_file", cfg.StateFile)

	select {
	case <-ctx.Done():
	case err := <-errc:
		log.Error("listener", "err", err.Error())
	}
	// Pearl first, then let in-flight FLOP requests finish.
	o.Shutdown()
	sctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	gate.close()
	_ = proxySrv.Shutdown(sctx)
	_ = adminSrv.Shutdown(sctx)
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(sctx)
	}
	log.Info("stopped")
}

// throttleHandler shows the throttle settings in force (GET) and changes them (POST). The
// parameters carry the names of the config file's keys; those left out keep their value.
func throttleHandler(o *Scheduler, cfgPath string) http.HandlerFunc {
	type reply struct {
		Preemption          string `json:"preemption"`
		ThrottlePeriod      string `json:"throttle_period"`
		ThrottleOn          string `json:"throttle_on"`
		ThrottleResumeAfter string `json:"throttle_resume_after"`
		Note                string `json:"note,omitempty"`
	}
	write := func(w http.ResponseWriter, t Throttling, note string) {
		mode := "kill"
		if t.Throttle {
			mode = "throttle"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply{mode, t.Period.String(), t.On.String(), t.ResumeAfter.String(), note})
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			write(w, o.Throttling(), "")
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "GET, or POST ?preemption=kill|throttle&throttle_period=5s&throttle_on=100ms&throttle_resume_after=5s", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		if len(q) == 0 {
			http.Error(w, "nothing to change: give preemption, throttle_period, throttle_on or throttle_resume_after", http.StatusBadRequest)
			return
		}
		before := o.Throttling()
		t, err := o.UpdateThrottling(func(t *Throttling) error {
			for name, v := range q {
				var err error
				switch name {
				case "preemption":
					if v[0] != "kill" && v[0] != "throttle" {
						return errors.New("preemption must be kill or throttle")
					}
					t.Throttle = v[0] == "throttle"
				case "throttle_period":
					t.Period, err = time.ParseDuration(v[0])
				case "throttle_on":
					t.On, err = time.ParseDuration(v[0])
				case "throttle_resume_after":
					t.ResumeAfter, err = time.ParseDuration(v[0])
				default:
					return fmt.Errorf("unknown parameter %q", name)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		note := "Nothing changed: these are the settings already in force."
		if t != before {
			note = "In force now, until the next restart: a restart reads the config file again. To keep these settings, write them under scheduling: in " + cfgPath + "."
		}
		write(w, t, note)
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
