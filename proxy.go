package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"time"
)

type proxyFailedKey struct{}

// newProxyHandler is the admission proxy: what the FLOP worker calls instead of its backend.
// A GET on a passthrough path is forwarded as it is. Every other request counts as GPU work
// and goes through Admit first, so that a path nobody listed stops Pearl rather than slipping
// past it. backend returns the backend's current address, or nil while it is unknown.
func newProxyHandler(backend func() *url.URL, passthroughGET []string, o *Scheduler, m *Metrics, log *slog.Logger) http.Handler {
	passthrough := map[string]bool{}
	for _, p := range passthroughGET {
		passthrough[p] = true
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(backend())
			pr.Out.Host = pr.In.Host
		},
		FlushInterval: -1, // streamed responses pass through unbuffered
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if f, ok := r.Context().Value(proxyFailedKey{}).(*atomic.Bool); ok {
				f.Store(true)
			}
			m.Inc("proxy_errors_total")
			log.Error("proxy", "path", r.URL.Path, "err", err.Error())
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if backend() == nil {
			http.Error(w, "backend address unknown", http.StatusBadGateway)
			return
		}
		if r.Method == http.MethodGet && passthrough[r.URL.Path] {
			proxy.ServeHTTP(w, r)
			return
		}
		t0 := time.Now()
		release, waited, pearl := o.Admit(r.Context())
		failed := &atomic.Bool{}
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		proxy.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), proxyFailedKey{}, failed)))
		aborted := failed.Load() || r.Context().Err() != nil
		release(aborted)
		m.Inc("flop_requests_total", "path", r.URL.Path, "code", fmt.Sprint(rec.code))
		m.Observe("flop_request_duration_seconds", time.Since(t0).Seconds(), "pearl", pearl)
		log.Info("flop request", "method", r.Method, "path", r.URL.Path, "code", rec.code, "pearl", pearl, "admission_wait_ms", waited.Milliseconds(),
			"total_ms", time.Since(t0).Milliseconds(), "aborted", aborted)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
