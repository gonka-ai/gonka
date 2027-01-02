package memwatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"runtime/metrics"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultInterval   = 10 * time.Minute
	DefaultHeapTopN   = 12
	DefaultStackDepth = 8
)

type Process struct {
	HeapAlloc     uint64
	HeapInuse     uint64
	HeapIdle      uint64
	HeapReleased  uint64
	HeapObjects   uint64
	StackInuse    uint64
	Sys           uint64
	Goroutines    int
	NumGC         uint64
	NextGC        uint64
	GCCPUFraction float64
}

const (
	metricHeapObjectsBytes = "/memory/classes/heap/objects:bytes"
	metricHeapUnusedBytes  = "/memory/classes/heap/unused:bytes"
	metricHeapFreeBytes    = "/memory/classes/heap/free:bytes"
	metricHeapReleased     = "/memory/classes/heap/released:bytes"
	metricHeapObjects      = "/gc/heap/objects:objects"
	metricHeapStacks       = "/memory/classes/heap/stacks:bytes"
	metricMemoryTotal      = "/memory/classes/total:bytes"
	metricGoroutines       = "/sched/goroutines:goroutines"
	metricGCCycles         = "/gc/cycles/total:gc-cycles"
	metricHeapGoal         = "/gc/heap/goal:bytes"
	metricGCCPUSeconds     = "/cpu/classes/gc/total:cpu-seconds"
	metricCPUSeconds       = "/cpu/classes/total:cpu-seconds"
)

func ReadProcess() (Process, error) {
	samples := []metrics.Sample{
		{Name: metricHeapObjectsBytes},
		{Name: metricHeapUnusedBytes},
		{Name: metricHeapFreeBytes},
		{Name: metricHeapReleased},
		{Name: metricHeapObjects},
		{Name: metricHeapStacks},
		{Name: metricMemoryTotal},
		{Name: metricGoroutines},
		{Name: metricGCCycles},
		{Name: metricHeapGoal},
		{Name: metricGCCPUSeconds},
		{Name: metricCPUSeconds},
	}
	metrics.Read(samples)
	for _, sample := range samples[:10] {
		if sample.Value.Kind() != metrics.KindUint64 {
			return Process{}, fmt.Errorf("metric %s kind %v", sample.Name, sample.Value.Kind())
		}
	}
	for _, sample := range samples[10:] {
		if sample.Value.Kind() != metrics.KindFloat64 {
			return Process{}, fmt.Errorf("metric %s kind %v", sample.Name, sample.Value.Kind())
		}
	}
	objects := samples[0].Value.Uint64()
	unused := samples[1].Value.Uint64()
	free := samples[2].Value.Uint64()
	released := samples[3].Value.Uint64()
	var gcFraction float64
	if total := samples[11].Value.Float64(); total > 0 {
		gcFraction = samples[10].Value.Float64() / total
	}
	return Process{
		HeapAlloc:     objects,
		HeapInuse:     objects + unused,
		HeapIdle:      free + released,
		HeapReleased:  released,
		HeapObjects:   samples[4].Value.Uint64(),
		StackInuse:    samples[5].Value.Uint64(),
		Sys:           samples[6].Value.Uint64(),
		Goroutines:    int(samples[7].Value.Uint64()),
		NumGC:         samples[8].Value.Uint64(),
		NextGC:        samples[9].Value.Uint64(),
		GCCPUFraction: gcFraction,
	}, nil
}

type HeapTop struct {
	Rank         int    `json:"rank"`
	InUseBytes   int64  `json:"inuse_bytes"`
	InUseObjects int64  `json:"inuse_objects"`
	Stack        string `json:"stack"`
}

func TopHeap(limit, depth int) []HeapTop {
	if limit <= 0 {
		return nil
	}
	if depth <= 0 {
		depth = DefaultStackDepth
	}
	n, _ := runtime.MemProfile(nil, false)
	if n == 0 {
		return nil
	}
	records := make([]runtime.MemProfileRecord, n)
	n, ok := runtime.MemProfile(records, false)
	if !ok {
		records = make([]runtime.MemProfileRecord, n)
		n, ok = runtime.MemProfile(records, false)
		if !ok {
			return nil
		}
	}
	records = records[:n]
	sort.Slice(records, func(i, j int) bool {
		return records[i].InUseBytes() > records[j].InUseBytes()
	})
	if len(records) > limit {
		records = records[:limit]
	}
	out := make([]HeapTop, 0, len(records))
	for i, rec := range records {
		if rec.InUseBytes() == 0 {
			break
		}
		out = append(out, HeapTop{
			Rank:         i + 1,
			InUseBytes:   rec.InUseBytes(),
			InUseObjects: rec.InUseObjects(),
			Stack:        stackLine(rec.Stack(), depth),
		})
	}
	return out
}

func stackLine(pcs []uintptr, depth int) string {
	frames := runtime.CallersFrames(pcs)
	var b strings.Builder
	for written := 0; written < depth; written++ {
		frame, more := frames.Next()
		if frame.Function == "" {
			if !more {
				break
			}
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(';')
		}
		b.WriteString(frame.Function)
		if !more {
			break
		}
	}
	return b.String()
}

type Inventory interface {
	LogAttrs() []any
}

type Snapshot struct {
	At      time.Time
	Process Process
	Heap    []HeapTop
	inv     Inventory
}

func (s Snapshot) Inventory() Inventory { return s.inv }

func (s Snapshot) MarshalJSON() ([]byte, error) {
	base, err := json.Marshal(struct {
		At           time.Time `json:"sampled_at"`
		HeapAlloc    uint64    `json:"heap_alloc"`
		HeapInuse    uint64    `json:"heap_inuse"`
		HeapIdle     uint64    `json:"heap_idle"`
		HeapReleased uint64    `json:"heap_released"`
		HeapObjects  uint64    `json:"heap_objects"`
		StackInuse   uint64    `json:"stack_inuse"`
		Sys          uint64    `json:"sys"`
		Goroutines   int       `json:"goroutines"`
		NumGC        uint64    `json:"num_gc"`
		Heap         []HeapTop `json:"heap"`
	}{
		At:           s.At,
		HeapAlloc:    s.Process.HeapAlloc,
		HeapInuse:    s.Process.HeapInuse,
		HeapIdle:     s.Process.HeapIdle,
		HeapReleased: s.Process.HeapReleased,
		HeapObjects:  s.Process.HeapObjects,
		StackInuse:   s.Process.StackInuse,
		Sys:          s.Process.Sys,
		Goroutines:   s.Process.Goroutines,
		NumGC:        s.Process.NumGC,
		Heap:         s.Heap,
	})
	if err != nil || s.inv == nil {
		return base, err
	}
	extra, err := json.Marshal(s.inv)
	if err != nil {
		return nil, err
	}
	return mergeJSONObjects(base, extra)
}

func mergeJSONObjects(base, extra []byte) ([]byte, error) {
	var a, b map[string]json.RawMessage
	if err := json.Unmarshal(base, &a); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(extra, &b); err != nil {
		return nil, fmt.Errorf("memory inventory must encode as a JSON object: %w", err)
	}
	if a == nil {
		a = map[string]json.RawMessage{}
	}
	for k, v := range b {
		a[k] = v
	}
	return json.Marshal(a)
}

type Config struct {
	Interval   time.Duration
	HeapTopN   int
	StackDepth int
	Inventory  func() Inventory
	OnSample   func(Snapshot)
}

// See docs/memory-snapshot.md, "What is read".
type Logger struct {
	cfg Config

	mu     sync.Mutex
	latest Snapshot
	wg     sync.WaitGroup
}

func New(cfg Config) *Logger {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.HeapTopN <= 0 {
		cfg.HeapTopN = DefaultHeapTopN
	}
	if cfg.StackDepth <= 0 {
		cfg.StackDepth = DefaultStackDepth
	}
	return &Logger{cfg: cfg}
}

func (l *Logger) Start(ctx context.Context) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.Sample()
		ticker := time.NewTicker(l.cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				l.Sample()
			}
		}
	}()
}

func (l *Logger) Wait() {
	if l == nil {
		return
	}
	l.wg.Wait()
}

func (l *Logger) Sample() {
	if l == nil {
		return
	}
	proc, err := ReadProcess()
	if err != nil {
		slog.Error("memory snapshot", "error", err)
		return
	}
	var inv Inventory
	if l.cfg.Inventory != nil {
		inv = l.cfg.Inventory()
	}
	snap := Snapshot{
		At:      time.Now().UTC(),
		Process: proc,
		Heap:    TopHeap(l.cfg.HeapTopN, l.cfg.StackDepth),
		inv:     inv,
	}
	l.mu.Lock()
	l.latest = snap
	l.mu.Unlock()
	if l.cfg.OnSample != nil {
		l.cfg.OnSample(snap)
	}
	attrs := []any{
		"heap_alloc", proc.HeapAlloc,
		"heap_inuse", proc.HeapInuse,
		"heap_idle", proc.HeapIdle,
		"heap_released", proc.HeapReleased,
		"heap_objects", proc.HeapObjects,
		"stack_inuse", proc.StackInuse,
		"sys", proc.Sys,
		"goroutines", proc.Goroutines,
		"num_gc", proc.NumGC,
	}
	if inv != nil {
		attrs = append(attrs, inv.LogAttrs()...)
	}
	if stats, ok := TakeChallengeStats(); ok {
		attrs = append(attrs,
			"challenge_requests", stats.Requests,
			"challenge_bytes_min", stats.BytesMin,
			"challenge_bytes_max", stats.BytesMax,
			"challenge_bytes_avg", stats.BytesAvg,
		)
	}
	slog.Info("memory snapshot", attrs...)
	for _, line := range snap.Heap {
		slog.Info("memory heap",
			"rank", line.Rank,
			"inuse_bytes", line.InUseBytes,
			"inuse_objects", line.InUseObjects,
			"stack", line.Stack,
		)
	}
}

func (l *Logger) Latest() Snapshot {
	if l == nil {
		return Snapshot{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.latest
}

func (l *Logger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := json.Marshal(l.Latest())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	buf.WriteByte('\n')
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(buf.Bytes())
}
