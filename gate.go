package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// The FLOP worker decides whether a model is loaded by opening a TCP connection to its backend
// address: refused means no, anything else yes. It measures the GPU for its calibration only
// when the answer is no. With the proxy at that address the answer was always yes, and the
// worker skipped the measurement. So the proxy listens only while the backend's own port does.

// listenGate opens and closes the proxy's listener to match the backend's port.
type listenGate struct {
	addr string
	srv  *http.Server
	// accepting asks the backend's port. known is false when the answer could not be had
	// (Docker did not answer): the listener then stays as it is.
	accepting func(ctx context.Context) (accepting, known bool)
	log       *slog.Logger
	m         *Metrics
	errc      chan<- error // a Serve that ended for another reason than our Close

	mu sync.Mutex
	l  net.Listener
}

// sync makes one pass. It returns whether the proxy listens afterwards.
func (g *listenGate) sync(ctx context.Context) bool {
	want, known := g.accepting(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !known:
	case want && g.l == nil:
		l, err := net.Listen("tcp", g.addr)
		if err != nil {
			// The backend listens and the proxy cannot: the worker has no way to its backend,
			// and nothing would stand between its turns and Pearl. End the scheduler, as a
			// failed listen at start always did; the supervisor removes Pearl and starts it again.
			g.log.Error("proxy listener", "addr", g.addr, "err", err.Error())
			select {
			case g.errc <- err:
			default: // one is already on its way
			}
			break
		}
		g.l = l
		g.log.Info("proxy listening: the backend's port accepts connections", "addr", g.addr)
		go func() {
			// Serve returns when the listener is closed; connections in flight go on.
			if err := g.srv.Serve(l); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
				g.errc <- err
			}
		}()
	case !want && g.l != nil:
		_ = g.l.Close()
		g.l = nil
		g.log.Warn("proxy listener closed: the backend's port refuses connections, and the worker must see the same", "addr", g.addr)
	}
	g.m.Set("proxy_listening", b2f(g.l != nil))
	return g.l != nil
}

func (g *listenGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.l != nil {
		_ = g.l.Close()
		g.l = nil
	}
}

// portAccepting applies the worker's own rule to an address: only a refused connection means
// that nothing listens. A timeout or any other error counts as listening.
func portAccepting(ctx context.Context, u *url.URL) bool {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", u.Host)
	if err == nil {
		_ = conn.Close()
		return true
	}
	return !errors.Is(err, syscall.ECONNREFUSED)
}

// loadState reads the state file. A missing file is an empty state. A file that cannot be
// read or understood is a fault: what it held is unknown, and it may have been a fault.
func loadState(path string) SavedState {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return SavedState{}
	}
	var s SavedState
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil {
		return SavedState{Fault: "state_file_unreadable"}
	}
	return s
}

// saveState replaces the state file in one step.
func saveState(path string, s SavedState) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
