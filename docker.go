package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// dockerAPI talks to the Docker Engine over its unix socket. Access to that socket is
// host-root: the scheduler uses only the calls below, all on named containers.
type dockerAPI struct{ hc *http.Client }

func newDockerAPI(socket string) *dockerAPI {
	return &dockerAPI{hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}}
}

func (d *dockerAPI) do(ctx context.Context, method, path string, body any, out any, okCodes ...int) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, "http://docker"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	for _, c := range okCodes {
		if resp.StatusCode == c {
			if out != nil && len(raw) > 0 {
				return c, json.Unmarshal(raw, out)
			}
			return c, nil
		}
	}
	return resp.StatusCode, fmt.Errorf("docker %s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
}

type containerInfo struct {
	State struct {
		Running  bool
		Paused   bool
		ExitCode int
	}
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
}

// inspect returns nil, nil for a container that does not exist.
func (d *dockerAPI) inspect(ctx context.Context, name string) (*containerInfo, error) {
	var ci containerInfo
	code, err := d.do(ctx, "GET", "/containers/"+url.PathEscape(name)+"/json", nil, &ci, 200, 404)
	if err != nil || code == 404 {
		return nil, err
	}
	return &ci, nil
}

// pids are the host PIDs of a container's processes.
func (d *dockerAPI) pids(ctx context.Context, name string) (map[int]bool, error) {
	var top struct {
		Titles    []string
		Processes [][]string
	}
	if _, err := d.do(ctx, "GET", "/containers/"+url.PathEscape(name)+"/top", nil, &top, 200); err != nil {
		return nil, err
	}
	col := -1
	for i, t := range top.Titles {
		if t == "PID" {
			col = i
		}
	}
	if col < 0 {
		return nil, fmt.Errorf("docker top: no PID column")
	}
	out := map[int]bool{}
	for _, p := range top.Processes {
		if n, err := strconv.Atoi(p[col]); err == nil {
			out[n] = true
		}
	}
	return out, nil
}

// pearlContainer implements PearlRuntime.
type pearlContainer struct {
	d       *dockerAPI
	name    string
	image   string
	cmd     []string
	gpuUUID string
	paused  atomic.Bool // the container may be frozen
}

func (p *pearlContainer) Start(ctx context.Context) error {
	_, _ = p.d.do(ctx, "DELETE", "/containers/"+p.name+"?force=true", nil, nil, 204, 404)
	spec := map[string]any{
		"Image":  p.image,
		"Cmd":    p.cmd,
		"Labels": map[string]string{"managed-by": "flop-pearl-scheduler"},
		"HostConfig": map[string]any{
			// Only the scheduler starts Pearl: no restart policy that could race it.
			"RestartPolicy": map[string]any{"Name": "no"},
			"DeviceRequests": []map[string]any{{
				"Driver": "nvidia", "DeviceIDs": []string{p.gpuUUID}, "Capabilities": [][]string{{"gpu"}},
			}},
		},
	}
	if _, err := p.d.do(ctx, "POST", "/containers/create?name="+url.QueryEscape(p.name), spec, nil, 201); err != nil {
		return err
	}
	_, err := p.d.do(ctx, "POST", "/containers/"+p.name+"/start", nil, nil, 204, 304)
	return err
}

func (p *pearlContainer) Kill(ctx context.Context) error {
	// 409: not running. 404: no such container. Both mean there is nothing to kill.
	_, err := p.d.do(ctx, "POST", "/containers/"+p.name+"/kill?signal=SIGKILL", nil, nil, 204, 404, 409)
	if p.paused.Swap(false) {
		// A frozen container is killed with the kill above on cgroup v2. Thawing it as well
		// costs nothing and covers a Docker that leaves the signal pending until then.
		_, _ = p.d.do(ctx, "POST", "/containers/"+p.name+"/unpause", nil, nil, 204)
	}
	return err
}

// Pause freezes the container through Docker (the cgroup freezer). Docker answers once the
// kernel reports the cgroup frozen. The process, its CUDA context and its VRAM stay.
func (p *pearlContainer) Pause(ctx context.Context) error {
	p.paused.Store(true)
	return p.setPaused(ctx, "pause", true)
}

func (p *pearlContainer) Unpause(ctx context.Context) error {
	err := p.setPaused(ctx, "unpause", false)
	if err == nil {
		p.paused.Store(false)
	}
	return err
}

// setPaused makes the call and, when Docker refuses it, accepts a container that is already
// in the wanted state: Docker answers 409 or 500 for "already paused" and "not paused".
func (p *pearlContainer) setPaused(ctx context.Context, verb string, want bool) error {
	_, err := p.d.do(ctx, "POST", "/containers/"+p.name+"/"+verb, nil, nil, 204)
	if err == nil {
		return nil
	}
	ci, ierr := p.d.inspect(ctx, p.name)
	if ierr == nil && ci != nil && ci.State.Running && ci.State.Paused == want {
		return nil
	}
	return err
}

func (p *pearlContainer) Running(ctx context.Context) (bool, error) {
	ci, err := p.d.inspect(ctx, p.name)
	if err != nil || ci == nil {
		return false, err
	}
	return ci.State.Running, nil
}

func (p *pearlContainer) Remove(ctx context.Context) error {
	_, err := p.d.do(ctx, "DELETE", "/containers/"+p.name+"?force=true", nil, nil, 204, 404)
	return err
}

// nvidiaGPU implements GPUView with nvidia-smi. Utilization is deliberately not read here: it
// says nothing about work that has not started yet.
type nvidiaGPU struct {
	d       *dockerAPI
	uuid    string
	backend string // FLOP backend container
	pearl   string // Pearl container

	mu    sync.Mutex
	owner map[int]string // whose each compute process on the GPU is: procFLOP, procPearl or procOther
}

func (g *nvidiaGPU) smi(ctx context.Context, args ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", append([]string{"-i", g.uuid, "--format=csv,noheader,nounits"}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

// runningPIDs are the PIDs of a container, and none for one that is absent or stopped.
func (d *dockerAPI) runningPIDs(ctx context.Context, name string) (map[int]bool, error) {
	ci, err := d.inspect(ctx, name)
	if err != nil || ci == nil || !ci.State.Running {
		return map[int]bool{}, err
	}
	return d.pids(ctx, name)
}

// Procs sorts the compute processes on the GPU by owner. A process keeps the owner it was
// first given for as long as it stays on the GPU: a killed Pearl is listed by nvidia-smi for
// a moment after its container has gone, and must not be taken for somebody else's work then.
// A process of neither container is looked up again on every call. Docker is asked only when
// such a process is there, so the usual call costs one nvidia-smi.
func (g *nvidiaGPU) Procs(ctx context.Context) (GPUProcs, error) {
	lines, err := g.smi(ctx, "--query-compute-apps=pid")
	if err != nil {
		return GPUProcs{}, err
	}
	pids := make([]int, 0, len(lines))
	for _, l := range lines {
		pid, err := strconv.Atoi(l)
		if err != nil {
			return GPUProcs{}, fmt.Errorf("nvidia-smi pid %q", l)
		}
		pids = append(pids, pid)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return classify(pids, &g.owner, func() (flop, pearl map[int]bool, err error) {
		if flop, err = g.d.runningPIDs(ctx, g.backend); err != nil {
			return nil, nil, err
		}
		pearl, err = g.d.runningPIDs(ctx, g.pearl)
		return flop, pearl, err
	})
}

// classify is the bookkeeping of Procs. owners is the memory between calls; containers asks
// Docker for the PIDs of the two containers and is called only when a PID needs it.
func classify(pids []int, owners *map[int]string, containers func() (flop, pearl map[int]bool, err error)) (GPUProcs, error) {
	next := make(map[int]string, len(pids))
	unknown := false
	for _, pid := range pids {
		if o := (*owners)[pid]; o == procFLOP || o == procPearl {
			next[pid] = o
		} else {
			unknown = true
		}
	}
	if unknown {
		flop, pearl, err := containers()
		if err != nil {
			return GPUProcs{}, err
		}
		for _, pid := range pids {
			switch {
			case next[pid] != "":
			case flop[pid]:
				next[pid] = procFLOP
			case pearl[pid]:
				next[pid] = procPearl
			default:
				next[pid] = procOther
			}
		}
	}
	*owners = next
	var out GPUProcs
	for _, pid := range pids {
		switch next[pid] {
		case procPearl:
			out.Pearl = append(out.Pearl, pid)
		case procOther:
			out.Other = append(out.Other, pid)
		}
	}
	return out, nil
}

func (g *nvidiaGPU) Memory(ctx context.Context) (usedMiB, totalMiB int, err error) {
	lines, err := g.smi(ctx, "--query-gpu=memory.used,memory.total")
	if err != nil || len(lines) != 1 {
		return 0, 0, fmt.Errorf("nvidia-smi memory: %v %v", lines, err)
	}
	f := strings.Split(lines[0], ",")
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("nvidia-smi memory: %q", lines[0])
	}
	usedMiB, e1 := strconv.Atoi(strings.TrimSpace(f[0]))
	totalMiB, e2 := strconv.Atoi(strings.TrimSpace(f[1]))
	if e1 != nil || e2 != nil {
		return 0, 0, fmt.Errorf("nvidia-smi memory: %q", lines[0])
	}
	return usedMiB, totalMiB, nil
}
