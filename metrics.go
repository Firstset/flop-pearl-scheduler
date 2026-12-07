package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

var buckets = []float64{0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3, 5, 10, 30}

type histogram struct {
	name   string
	labels string // rendered label pairs, without braces; empty for none
	counts []uint64
	sum    float64
	n      uint64
}

// Metrics is a small Prometheus text exporter: counters, gauges and fixed-bucket histograms.
type Metrics struct {
	mu       sync.Mutex
	counters map[string]float64
	gauges   map[string]float64
	hists    map[string]*histogram
}

func NewMetrics() *Metrics {
	return &Metrics{counters: map[string]float64{}, gauges: map[string]float64{}, hists: map[string]*histogram{}}
}

func labelPairs(kv ...string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf("%s=%q", kv[i], kv[i+1]))
	}
	return strings.Join(parts, ",")
}

func series(name string, kv ...string) string {
	if len(kv) == 0 {
		return name
	}
	return name + "{" + labelPairs(kv...) + "}"
}

func (m *Metrics) Inc(name string, kv ...string) { m.Add(name, 1, kv...) }

// Add raises a counter by v. Adding 0 creates the series, so that it is there from the first
// scrape and a rate over it does not start with a gap.
func (m *Metrics) Add(name string, v float64, kv ...string) {
	m.mu.Lock()
	m.counters[series(name, kv...)] += v
	m.mu.Unlock()
}

func (m *Metrics) Set(name string, v float64, kv ...string) {
	m.mu.Lock()
	m.gauges[series(name, kv...)] = v
	m.mu.Unlock()
}

func (m *Metrics) SetState(s State) {
	for _, x := range allStates {
		v := 0.0
		if x == s {
			v = 1
		}
		m.Set("scheduler_state", v, "state", string(x))
	}
}

func (m *Metrics) SetActive(n int) { m.Set("flop_active_jobs", float64(n)) }

func (m *Metrics) Observe(name string, v float64, kv ...string) {
	m.mu.Lock()
	key := series(name, kv...)
	h := m.hists[key]
	if h == nil {
		h = &histogram{name: name, labels: labelPairs(kv...), counts: make([]uint64, len(buckets))}
		m.hists[key] = h
	}
	for i, b := range buckets {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.n++
	m.mu.Unlock()
}

func metricName(seriesKey string) string {
	if i := strings.IndexByte(seriesKey, '{'); i >= 0 {
		return seriesKey[:i]
	}
	return seriesKey
}

func (m *Metrics) Write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	const prefix = "flop_pearl_"
	for _, set := range []struct {
		kind   string
		values map[string]float64
	}{{"counter", m.counters}, {"gauge", m.gauges}} {
		keys := make([]string, 0, len(set.values))
		for k := range set.values {
			keys = append(keys, k)
		}
		// By metric name first, so that one name's series follow its TYPE line together.
		sort.Slice(keys, func(i, j int) bool {
			if a, b := metricName(keys[i]), metricName(keys[j]); a != b {
				return a < b
			}
			return keys[i] < keys[j]
		})
		last := ""
		for _, k := range keys {
			if name := metricName(k); name != last {
				fmt.Fprintf(w, "# TYPE %s%s %s\n", prefix, name, set.kind)
				last = name
			}
			fmt.Fprintf(w, "%s%s %g\n", prefix, k, set.values[k])
		}
	}
	keys := make([]string, 0, len(m.hists))
	for k := range m.hists {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if a, b := m.hists[keys[i]].name, m.hists[keys[j]].name; a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	last := ""
	for _, k := range keys {
		h := m.hists[k]
		if h.name != last {
			fmt.Fprintf(w, "# TYPE %s%s histogram\n", prefix, h.name)
			last = h.name
		}
		sep, braced := "", ""
		if h.labels != "" {
			sep, braced = h.labels+",", "{"+h.labels+"}"
		}
		for i, b := range buckets {
			fmt.Fprintf(w, "%s%s_bucket{%sle=\"%g\"} %d\n", prefix, h.name, sep, b, h.counts[i])
		}
		fmt.Fprintf(w, "%s%s_bucket{%sle=\"+Inf\"} %d\n", prefix, h.name, sep, h.n)
		fmt.Fprintf(w, "%s%s_sum%s %g\n%s%s_count%s %d\n", prefix, h.name, braced, h.sum, prefix, h.name, braced, h.n)
	}
}
