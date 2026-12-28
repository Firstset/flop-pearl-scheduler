package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// A chat completion of about the size a FLOP turn exchanges.
var (
	benchRequest  = bytes.Repeat([]byte("p"), 2<<10)
	benchResponse = bytes.Repeat([]byte("r"), 4<<10)
)

func benchBackend(tb testing.TB) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(benchResponse)
	}))
	tb.Cleanup(srv.Close)
	return srv
}

// benchProxy is the admission proxy in front of backend, with a healthy scheduler that has no
// Pearl on the GPU: the path every request takes when nothing has to be frozen or killed.
func benchProxy(tb testing.TB, backend *httptest.Server) *httptest.Server {
	u, err := url.Parse(backend.URL)
	if err != nil {
		tb.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := NewMetrics()
	o := NewScheduler(Settings{DryRun: true, IdleCooldown: time.Hour, PreemptionTimeout: time.Second, CancelHold: time.Second,
		FastStaleAfter: time.Hour, SlowStaleAfter: time.Hour}, &fakePearl{}, &fakePearl{}, log, m)
	o.SetFast(FastHealth{At: time.Now(), DockerOK: true, GPUOK: true})
	o.SetSlow(SlowHealth{At: time.Now(), BackendOK: true, WorkerAlive: true})
	o.SetProcs(ProcsHealth{At: time.Now(), OK: true})
	o.Tick()
	srv := httptest.NewServer(newProxyHandler(func() *url.URL { return u }, []string{"/health"}, o, m, log))
	tb.Cleanup(srv.Close)
	return srv
}

func post(tb testing.TB, c *http.Client, base string) {
	resp, err := c.Post(base+"/v1/chat/completions", "application/json", bytes.NewReader(benchRequest))
	if err != nil {
		tb.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || int(n) != len(benchResponse) {
		tb.Fatalf("status %d, %d bytes", resp.StatusCode, n)
	}
}

func TestProxyForwards(t *testing.T) {
	backend := benchBackend(t)
	proxy := benchProxy(t, backend)
	post(t, proxy.Client(), proxy.URL)
	resp, err := proxy.Client().Get(proxy.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("passthrough GET: status %d", resp.StatusCode)
	}
}

// BenchmarkDirect and BenchmarkProxy send the same request to the same backend over loopback,
// without and with the scheduler in between. The difference is what the proxy adds to a FLOP
// request when Pearl is not on the GPU: the second HTTP hop, admission, metrics and the log line.
func BenchmarkDirect(b *testing.B) {
	backend := benchBackend(b)
	c := backend.Client()
	post(b, c, backend.URL)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		post(b, c, backend.URL)
	}
}

func BenchmarkProxy(b *testing.B) {
	backend := benchBackend(b)
	proxy := benchProxy(b, backend)
	c := proxy.Client()
	post(b, c, proxy.URL)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		post(b, c, proxy.URL)
	}
}
