package gangway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// labelAlphabet is 64 characters that need no JSON escaping, which is what lets
// the keys below stay distinct while staying as short as they can.
const labelAlphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_"

// labelKey returns the i-th distinct key in the shortest spelling available.
func labelKey(i int) string {
	if i == 0 {
		return labelAlphabet[:1]
	}

	var key []byte
	for i > 0 {
		key = append(key, labelAlphabet[i%len(labelAlphabet)])
		i /= len(labelAlphabet)
	}

	return string(key)
}

// denseLabelsBody builds the container inspect response of at most size bytes
// that costs the most to decode: the JSON is nearly all Labels, and every entry
// is the shortest distinct key with an empty value, so each byte of body buys
// as much map as it can. A single large label value, or a response padded with
// fields the proxy drops, costs a fraction of this.
//
// keyPrefix goes in front of every key, which is what lets a case configure a
// label allowlist that keeps all of them or none. It makes each key one byte
// longer and so the body very slightly less dense, which is why the rows
// measuring the decoder itself leave it empty.
func denseLabelsBody(size int, keyPrefix string) []byte {
	const open, tail = `{"Config":{"Image":"i","Labels":{`, `}}}`

	body := make([]byte, 0, size)
	body = append(body, open...)

	for i := 0; ; i++ {
		entry := `"` + keyPrefix + labelKey(i) + `":""`
		if i > 0 {
			entry = "," + entry
		}

		if len(body)+len(entry)+len(tail) > size {
			break
		}

		body = append(body, entry...)
	}

	return append(body, tail...)
}

// liveHeap reports the heap that survives collection. Two cycles, because the
// first can leave finalizable objects behind for the second to reclaim.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return int64(stats.HeapAlloc)
}

// TestWorstCaseMemoryBoundsASaturatedProxy pins the load case the sizing
// formula exists for, and the one an OOM kill comes out of: every concurrency
// slot holding a maximal, worst-shaped response at the same time, which is the
// state a burst of attestations puts the proxy in. Every response is decoded
// concurrently and all of them are kept alive together, because what the
// process has to fit is their sum and not the largest of them.
//
// What a slot holds is measured across the whole path a response takes, not
// only its ends: the bytes read from Docker, the map they decoded to, the label
// filter applied to that map, and the response encoded beside it. The filter is
// on this path because it is the one step that could hold a second copy of the
// most expensive object in the process, and a bound measured without it would
// be a bound on a different program.
//
// The first rows carry the same total of upstream JSON and differ only in how
// it is split between response size and concurrency; the 1 MiB row is the
// shipped configuration. The last two add an allowlist at the size where the
// cost per byte peaks, keeping every label and then none of them.
func TestWorstCaseMemoryBoundsASaturatedProxy(t *testing.T) {
	for _, tc := range []struct {
		name             string
		maxResponseBytes int64
		maxConcurrent    int
		keyPrefix        string
		labelPrefixes    []string
	}{
		{name: "4 KiB x 2048", maxResponseBytes: 4 << 10, maxConcurrent: 2048},
		// Where the cost per byte peaks, so the row with the least margin
		// against the factor is the one that runs.
		{name: "16 KiB x 512", maxResponseBytes: 16 << 10, maxConcurrent: 512},
		{name: "64 KiB x 128", maxResponseBytes: 64 << 10, maxConcurrent: 128},
		{name: "the defaults", maxResponseBytes: DefaultMaxResponseBytes, maxConcurrent: DefaultMaxConcurrent},
		{name: "4 MiB x 2", maxResponseBytes: 4 << 20, maxConcurrent: 2},
		{
			name: "16 KiB x 512 keeping every label", maxResponseBytes: 16 << 10, maxConcurrent: 512,
			keyPrefix: "z", labelPrefixes: []string{"z"},
		},
		{
			name: "16 KiB x 512 keeping no label", maxResponseBytes: 16 << 10, maxConcurrent: 512,
			keyPrefix: "z", labelPrefixes: []string{"q"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				DockerSocket:     "/unused.sock",
				MaxResponseBytes: tc.maxResponseBytes,
				MaxConcurrent:    tc.maxConcurrent,
				LabelPrefixes:    tc.labelPrefixes,
				Logger:           slog.New(slog.NewJSONHandler(io.Discard, nil)),
			}.WithDefaults()

			h, err := NewHandler(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()

			body := denseLabelsBody(int(cfg.MaxResponseBytes), tc.keyPrefix)
			if int64(len(body)) > cfg.MaxResponseBytes {
				t.Fatalf("test body of %d bytes exceeds the limit it was built for", len(body))
			}

			base := liveHeap()

			// One slot's worth of state each: the bytes read off the socket,
			// what they decoded to, and the response encoded from it.
			raw := make([][]byte, cfg.MaxConcurrent)
			decoded := make([]containerInspect, cfg.MaxConcurrent)
			filtered := make([]containerConfig, cfg.MaxConcurrent)
			encoded := make([]*bytes.Buffer, cfg.MaxConcurrent)

			var slots sync.WaitGroup
			for i := range decoded {
				slots.Go(func() {
					// A private copy, because every slot reads its own response
					// off its own connection and no two share the bytes.
					raw[i] = append([]byte(nil), body...)

					if err := decodeJSON(bytes.NewReader(raw[i]), cfg.MaxResponseBytes, int64(len(raw[i])), &decoded[i]); err != nil {
						t.Error(err)
						return
					}

					config := *decoded[i].Config
					config.Labels = h.filterLabels(config.Labels)
					// Both the decoded response and the filtered one are held,
					// because in the handler both are reachable while the reply
					// is encoded: the decoded value is a live local until the
					// request returns. A filter that builds a second map is a
					// second copy of the most expensive object in the process,
					// and this is the moment at which it exists.
					filtered[i] = config

					buf := getBuffer()
					if err := encodeJSON(buf, containerResponse{Config: config}); err != nil {
						t.Error(err)
						return
					}

					encoded[i] = buf
				})
			}
			slots.Wait()
			if t.Failed() {
				return
			}

			peak := liveHeap() - base
			runtime.KeepAlive(raw)
			runtime.KeepAlive(decoded)
			runtime.KeepAlive(filtered)
			runtime.KeepAlive(encoded)

			budget := cfg.WorstCaseMemoryBytes()
			t.Logf("%d x %d B: %d bytes live, %d budgeted (x%.1f of the JSON, factor %d)",
				cfg.MaxConcurrent, cfg.MaxResponseBytes, peak, budget,
				float64(peak)/float64(int64(cfg.MaxConcurrent)*cfg.MaxResponseBytes), responseMemoryFactor)

			if peak > budget {
				t.Errorf("%d requests of %d bytes hold %d bytes of live heap, over the %d bytes WorstCaseMemoryBytes promises",
					cfg.MaxConcurrent, cfg.MaxResponseBytes, peak, budget)
			}
		})
	}
}

// TestMemoryLimitWarningTracksTheConfiguredLimits covers the one place the
// limits are held against the memory the runtime was actually given. A
// configuration that does not fit has to say so at start-up; the alternative is
// an operator learning it from an exit code during the first burst.
func TestMemoryLimitWarningTracksTheConfiguredLimits(t *testing.T) {
	defaults := Config{DockerSocket: "/unused.sock"}.WithDefaults()
	worstCase := defaults.WorstCaseMemoryBytes()

	// The limit is process-wide, so it goes back to whatever this binary was
	// started with before the next test runs.
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })

	for name, tc := range map[string]struct {
		limit int64
		warn  bool
	}{
		"the documented deployment": {limit: 448 << 20},
		"exactly the headroom":      {limit: worstCase * memoryHeadroomFactor},
		"a byte under it":           {limit: worstCase*memoryHeadroomFactor - 1, warn: true},
		"only the worst case":       {limit: worstCase, warn: true},
		"no limit to check against": {limit: math.MaxInt64},
	} {
		t.Run(name, func(t *testing.T) {
			var records bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&records, &slog.HandlerOptions{Level: slog.LevelWarn}))

			debug.SetMemoryLimit(tc.limit)
			warnOnMemoryLimit(log, defaults)

			if warned := records.Len() > 0; warned != tc.warn {
				t.Errorf("warned = %v, want %v (limit %d, worst case %d): %s",
					warned, tc.warn, tc.limit, worstCase, records.String())
			}
		})
	}
}

// These fixtures model metadata shapes, not measured production traffic.
// Construction and verification are outside the timed part of each benchmark.
func performanceContainer(labels, valueBytes, envBytes int) []byte {
	values := make(map[string]string, labels)
	for i := range labels {
		values[fmt.Sprintf("io.example.annotation.%04d", i)] = strings.Repeat("v", valueBytes)
	}
	body, err := json.Marshal(map[string]any{
		"Id": strings.Repeat("a", 64),
		"Config": map[string]any{
			"Image":  "registry.example.com/team/app:v1",
			"Labels": values,
			"Env":    []string{"SECRET=" + strings.Repeat("x", envBytes)},
		},
		"HostConfig": map[string]any{"Binds": []string{"/private:/data"}},
		"State":      map[string]any{"Status": "running", "Pid": 1234},
	})
	if err != nil {
		panic(err)
	}
	return body
}

func performanceImage() []byte {
	layers := make([]string, 128)
	for i := range layers {
		layers[i] = "sha256:" + strings.Repeat("a", 64)
	}
	body, err := json.Marshal(map[string]any{
		"Id":          "sha256:" + strings.Repeat("b", 64),
		"RepoDigests": []string{"registry.example.com/team/app@sha256:" + strings.Repeat("c", 64)},
		"RootFS":      map[string]any{"Type": "layers", "Layers": layers},
		"Config":      map[string]any{"Env": []string{strings.Repeat("x", 2048)}},
	})
	if err != nil {
		panic(err)
	}
	return body
}

// A single image can be published under many repository names. Exercise a
// projected reply large enough to exceed the scratch pool retention limit.
func performanceImageAliases() []byte {
	image := imageInspect{ID: "sha256:" + strings.Repeat("b", 64)}
	for i := range 1024 {
		image.RepoDigests = append(image.RepoDigests, fmt.Sprintf("registry.example.com/team/app%d@%s", i, image.ID))
	}
	body, err := json.Marshal(image)
	if err != nil {
		panic(err)
	}
	return body
}

func performanceLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func performanceSocketDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("/tmp", "gw-perf-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			tb.Error(err)
		}
	})
	return dir
}

func performanceUpstream(tb testing.TB, body []byte, chunked bool) (string, *atomic.Int64) {
	tb.Helper()
	socket := filepath.Join(performanceSocketDir(tb), "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		tb.Fatal(err)
	}
	connections := new(atomic.Int64)
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == pingPath {
				w.Header().Set("Api-Version", "1.56")
				w.Header().Set("Content-Length", "2")
				_, _ = io.WriteString(w, "OK")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if chunked {
				w.(http.Flusher).Flush()
			} else {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			}
			_, _ = w.Write(body)
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		},
	}
	go func() { _ = server.Serve(listener) }()
	tb.Cleanup(func() { _ = server.Close() })
	return socket, connections
}

func BenchmarkDecodeJSON(b *testing.B) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"small", performanceContainer(12, 24, 2048)},
		{"labels", performanceContainer(256, 64, 8192)},
		{"large", performanceContainer(1024, 192, 128<<10)},
		{"dense", denseLabelsBody(1<<20, "")},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			for b.Loop() {
				var decoded containerInspect
				if err := decodeJSON(bytes.NewReader(tc.body), 1<<20, int64(len(tc.body)), &decoded); err != nil {
					b.Fatal(err)
				}
				if decoded.Config == nil || len(decoded.Config.Labels) == 0 {
					b.Fatal("fixture was not decoded")
				}
			}
		})
	}
}

func BenchmarkInspectPipeline(b *testing.B) {
	for _, count := range []int{0, 4, 64} {
		b.Run(fmt.Sprintf("prefixes%d", count), func(b *testing.B) {
			body := performanceContainer(256, 64, 8192)
			cfg := Config{DockerSocket: "/unused.sock", Logger: performanceLogger()}
			for i := range count {
				cfg.LabelPrefixes = append(cfg.LabelPrefixes, fmt.Sprintf("unmatched.%02d.", i))
			}
			h, err := NewHandler(cfg)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(h.Close)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				var decoded containerInspect
				if err := decodeJSON(bytes.NewReader(body), 1<<20, int64(len(body)), &decoded); err != nil {
					b.Fatal(err)
				}
				cfg := *decoded.Config
				cfg.Labels = h.filterLabels(cfg.Labels)
				buf := getBuffer()
				err := encodeJSON(buf, containerResponse{Config: cfg})
				putBuffer(buf)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Keep policies cover both favorable and unfavorable orderings of the original
// linear scan. Measuring misses alone would hide a common-match regression.
func BenchmarkInspectPolicyKeep(b *testing.B) {
	for _, at := range []int{0, 63} {
		b.Run(fmt.Sprintf("matchAt%d", at), func(b *testing.B) {
			body := performanceContainer(256, 64, 8192)
			cfg := Config{DockerSocket: "/unused.sock", Logger: performanceLogger()}
			for i := range 64 {
				cfg.LabelPrefixes = append(cfg.LabelPrefixes, fmt.Sprintf("unmatched.%02d.", i))
			}
			cfg.LabelPrefixes[at] = "io.example."
			h, err := NewHandler(cfg)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(h.Close)
			b.ReportAllocs()
			for b.Loop() {
				var decoded containerInspect
				if err := decodeJSON(bytes.NewReader(body), 1<<20, int64(len(body)), &decoded); err != nil {
					b.Fatal(err)
				}
				cfg := *decoded.Config
				cfg.Labels = h.filterLabels(cfg.Labels)
				if len(cfg.Labels) != 256 {
					b.Fatal("policy dropped allowed labels")
				}
				buf := getBuffer()
				err := encodeJSON(buf, containerResponse{Config: cfg})
				putBuffer(buf)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkProxy includes both HTTP connections, header parsing, upstream
// transport, decoding/filtering/encoding and reading the complete client reply.
// The mock daemon is in process; no benchmark talks to the real Docker socket.
func BenchmarkProxy(b *testing.B) {
	// A large ignored Env value also exercises response buffering without
	// letting map decoding and sorting hide its cost at the response limit.
	boundary := performanceContainer(12, 24, (1<<20)-len(performanceContainer(12, 24, 0)))
	for _, tc := range []struct {
		name, method, path string
		body               []byte
	}{
		{"container_small", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", performanceContainer(12, 24, 2048)},
		{"container_labels", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", performanceContainer(256, 64, 8192)},
		{"container_large", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", performanceContainer(1024, 192, 128<<10)},
		{"container_prefix64", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", performanceContainer(256, 64, 8192)},
		{"container_dense", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", denseLabelsBody(1<<20, "")},
		{"container_dense_chunked", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", denseLabelsBody(1<<20, "")},
		{"container_boundary", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", boundary},
		{"container_boundary_chunked", "GET", "/v1.56/containers/" + strings.Repeat("a", 64) + "/json", boundary},
		{"image", "GET", "/v1.56/images/registry.example.com/team/app:v1/json", performanceImage()},
		{"image_aliases", "GET", "/v1.56/images/app:v1/json", performanceImageAliases()},
		{"ping_GET", "GET", pingPath, nil},
		{"ping_HEAD", "HEAD", pingPath, nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			socket, connections := performanceUpstream(b, tc.body, strings.HasSuffix(tc.name, "_chunked"))
			// RunParallel starts GOMAXPROCS workers. Give each one a slot so
			// this benchmark measures successful requests at every CPU count.
			cfg := Config{
				DockerSocket:  socket,
				Logger:        performanceLogger(),
				MaxConcurrent: max(DefaultMaxConcurrent, runtime.GOMAXPROCS(0)),
			}
			if tc.name == "container_prefix64" {
				cfg.LabelPrefixes = strings.Split(performancePrefixes(64), ",")
			}
			h, err := NewHandler(cfg)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(h.Close)
			proxySocket := filepath.Join(performanceSocketDir(b), "proxy.sock")
			listener, err := Listen(proxySocket, 0o600)
			if err != nil {
				b.Fatal(err)
			}
			server := NewServer(h, h.UpstreamTimeout(), performanceLogger())
			go func() { _ = server.Serve(LimitConnections(listener, connectionsPerRequest*cfg.MaxConcurrent)) }()
			b.Cleanup(func() { _ = server.Close() })
			transport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", proxySocket)
				},
				MaxIdleConns:        cfg.MaxConcurrent,
				MaxIdleConnsPerHost: cfg.MaxConcurrent,
			}
			b.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			request := func() error {
				req, err := http.NewRequest(tc.method, upstreamHost+tc.path, nil)
				if err != nil {
					return err
				}
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("HTTP %d", resp.StatusCode)
				}
				return readErr
			}
			if err := request(); err != nil {
				b.Fatal(err)
			}
			started := connections.Load()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if err := request(); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(connections.Load()-started)/float64(b.N), "dials/op")
		})
	}
}

// TestPerformanceProcess is an opt-in, multi-process load/profiling harness.
// Only test binaries contain this instrumentation; no diagnostic endpoint is
// added to the service. The proxy and load generator can use separate quotas.
func TestPerformanceProcess(t *testing.T) {
	role := os.Getenv("GANGWAY_PERF_ROLE")
	if role == "" {
		t.Skip("opt-in performance process")
	}
	root := os.Getenv("GANGWAY_PERF_SOCKET_DIR")
	output := os.Getenv("GANGWAY_PERF_OUTPUT")
	if root == "" || output == "" {
		t.Fatal("GANGWAY_PERF_SOCKET_DIR and GANGWAY_PERF_OUTPUT are required")
	}
	for _, dir := range []string{root, output} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(output, role+".pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	switch role {
	case "backend":
		performanceBackendProcess(t, root, output)
	case "proxy":
		performanceProxyProcess(t, root, output)
	case "client":
		performanceClientProcess(t, root, output)
	default:
		t.Fatalf("unknown performance role %q", role)
	}
}

func performanceEnvInt(name string, fallback int) int {
	if value := os.Getenv(name); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			panic("invalid " + name)
		}
		return n
	}
	return fallback
}

func performanceWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	body, err := json.MarshalIndent(value, "", "  ")
	if err == nil {
		err = os.WriteFile(path, body, 0o600)
	}
	if err != nil {
		t.Error(err)
	}
}

func performanceBackendProcess(t *testing.T, root, output string) {
	scenario := os.Getenv("GANGWAY_PERF_SCENARIO")
	body := performanceContainer(12, 24, 2048)
	switch scenario {
	case "labels":
		body = performanceContainer(256, 64, 8192)
	case "large":
		body = performanceContainer(1024, 192, 128<<10)
	case "dense":
		body = denseLabelsBody(1<<20, "")
	case "boundary", "boundary_chunked":
		body = performanceContainer(12, 24, (1<<20)-len(performanceContainer(12, 24, 0)))
	}
	image := performanceImage()
	listener, err := net.Listen("unix", filepath.Join(root, "docker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var connections, requests, canceled atomic.Int64
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if scenario == "slow" || scenario == "cancel" || scenario == "timeout" {
				delay := 20 * time.Millisecond
				if scenario == "timeout" {
					delay = 200 * time.Millisecond
				}
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-r.Context().Done():
					canceled.Add(1)
					return
				}
			}
			reply := body
			if r.URL.Path == pingPath {
				reply = []byte("OK")
				w.Header().Set("Api-Version", "1.56")
			} else if strings.Contains(r.URL.Path, "/images/") {
				reply = image
			}
			if scenario == "boundary_chunked" && r.URL.Path != pingPath {
				w.(http.Flusher).Flush()
			} else {
				w.Header().Set("Content-Length", strconv.Itoa(len(reply)))
			}
			_, _ = w.Write(reply)
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	<-ctx.Done()
	if err := server.Close(); err != nil {
		t.Error(err)
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("backend Serve returned %v", err)
	}
	performanceWriteJSON(t, filepath.Join(output, "backend.json"), map[string]int64{
		"requests": requests.Load(), "connections": connections.Load(), "canceled": canceled.Load(),
	})
}

type performanceSample struct {
	ElapsedSeconds float64
	CPUSeconds     float64
	HeapAlloc      uint64
	HeapInuse      uint64
	TotalAlloc     uint64
	NumGC          uint32
	PauseTotalNs   uint64
	GCCPUFraction  float64
	Goroutines     int
	MaxRSSBytes    int64
}

func performanceReadSample(start time.Time) performanceSample {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	var usage syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	rss := int64(usage.Maxrss)
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	return performanceSample{
		ElapsedSeconds: time.Since(start).Seconds(),
		CPUSeconds:     float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6,
		HeapAlloc:      memory.HeapAlloc,
		HeapInuse:      memory.HeapInuse,
		TotalAlloc:     memory.TotalAlloc,
		NumGC:          memory.NumGC,
		PauseTotalNs:   memory.PauseTotalNs,
		GCCPUFraction:  memory.GCCPUFraction,
		Goroutines:     runtime.NumGoroutine(),
		MaxRSSBytes:    rss,
	}
}

func performanceSaveProfile(t *testing.T, output, name, profile string, debug int) {
	t.Helper()
	file, err := os.Create(filepath.Join(output, name))
	if err != nil {
		t.Error(err)
		return
	}
	if err := errors.Join(pprof.Lookup(profile).WriteTo(file, debug), file.Close()); err != nil {
		t.Error(err)
	}
}

func performanceProxyProcess(t *testing.T, root, output string) {
	args := []string{
		"--listen-socket=" + filepath.Join(root, "proxy.sock"),
		"--docker-socket=" + filepath.Join(root, "docker.sock"),
		"--max-rate=" + strconv.Itoa(performanceEnvInt("GANGWAY_PERF_RATE", 0)),
	}
	if count := performanceEnvInt("GANGWAY_PERF_PREFIXES", 0); count > 0 {
		args = append(args, "--label-prefix="+performancePrefixes(count))
	}
	if os.Getenv("GANGWAY_PERF_SCENARIO") == "timeout" {
		args = append(args, "--upstream-timeout=100ms")
	}
	opts, err := Parse(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if supportPeerCredentials() == nil {
		opts.Peers = PeerPolicy{UIDs: []uint32{uint32(os.Geteuid())}}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	start := time.Now()
	samples := []performanceSample{performanceReadSample(start)}
	stopSampling, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		count := 0
		for {
			select {
			case <-stopSampling:
				return
			case <-tick.C:
				samples = append(samples, performanceReadSample(start))
				count++
				if count == 6 || count == 20 || count == 60 {
					performanceSaveProfile(t, output, fmt.Sprintf("goroutine-%d.txt", count), "goroutine", 2)
					if os.Getenv("GANGWAY_PERF_HEAP") == "1" {
						runtime.GC()
						performanceSaveProfile(t, output, fmt.Sprintf("heap-%d.pprof", count), "heap", 0)
					}
				}
			}
		}
	}()
	err = Run(ctx, opts, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	close(stopSampling)
	<-sampled
	samples = append(samples, performanceReadSample(start))
	time.Sleep(200 * time.Millisecond)
	samples = append(samples, performanceReadSample(start))
	if os.Getenv("GANGWAY_PERF_HEAP") == "1" {
		// Separate live retention from garbage left by the last requests and
		// clear both generations of sync.Pool's GC-managed cache.
		runtime.GC()
		runtime.GC()
		samples = append(samples, performanceReadSample(start))
		performanceSaveProfile(t, output, "heap-stopped.pprof", "heap", 0)
	}
	performanceSaveProfile(t, output, "goroutine-stopped.txt", "goroutine", 2)
	performanceWriteJSON(t, filepath.Join(output, "proxy.json"), samples)
	if err != nil {
		t.Error(err)
	}
}

func performancePrefixes(count int) string {
	prefixes := make([]string, count)
	for i := range prefixes {
		prefixes[i] = fmt.Sprintf("unmatched.%02d.", i)
	}
	return strings.Join(prefixes, ",")
}

func performanceClientProcess(t *testing.T, root, output string) {
	clients := performanceEnvInt("GANGWAY_PERF_CLIENTS", 8)
	if clients < 1 {
		t.Fatal("at least one client is required")
	}
	duration := time.Duration(performanceEnvInt("GANGWAY_PERF_SECONDS", 10)) * time.Second
	scenario := os.Getenv("GANGWAY_PERF_SCENARIO")
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(root, "proxy.sock"))
		},
		MaxIdleConns: clients, MaxIdleConnsPerHost: clients, MaxConnsPerHost: clients,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	ready := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		resp, err := client.Head(upstreamHost + pingPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK || (scenario == "timeout" && resp.StatusCode == http.StatusGatewayTimeout) {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("proxy never became ready")
	}
	type result struct {
		Latencies      []int64
		Statuses       map[int]int
		Errors         int
		DeadlineErrors int
		CanceledErrors int
		OtherErrors    int
	}
	results := make([]result, clients)
	start := time.Now()
	deadline := start.Add(duration)
	var workers sync.WaitGroup
	for i := range results {
		workers.Go(func() {
			res := &results[i]
			res.Statuses = make(map[int]int)
			path := "/v1.56/containers/" + strings.Repeat("a", 64) + "/json"
			for time.Now().Before(deadline) {
				target := path
				if scenario == "mixed" && len(res.Latencies)%2 == 1 {
					target = "/v1.56/images/app:v1/json"
				} else if scenario == "ping" {
					target = pingPath
				} else if scenario == "denied" {
					target = "/containers/json"
				}
				ctx := context.Background()
				cancel := func() {}
				if scenario == "cancel" {
					ctx, cancel = context.WithTimeout(ctx, 2*time.Millisecond)
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamHost+target, nil)
				if err != nil {
					cancel()
					t.Error(err)
					return
				}
				before := time.Now()
				resp, err := client.Do(req)
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					res.Statuses[resp.StatusCode]++
				}
				cancel()
				if err != nil {
					res.Errors++
					switch {
					case errors.Is(err, context.DeadlineExceeded):
						res.DeadlineErrors++
					case errors.Is(err, context.Canceled):
						res.CanceledErrors++
					default:
						res.OtherErrors++
					}
				}
				res.Latencies = append(res.Latencies, time.Since(before).Nanoseconds())
			}
		})
	}
	workers.Wait()
	elapsed := time.Since(start).Seconds()
	var all []int64
	statuses := make(map[int]int)
	errorCount, deadlineErrors, canceledErrors, otherErrors := 0, 0, 0, 0
	for _, res := range results {
		all = append(all, res.Latencies...)
		for status, n := range res.Statuses {
			statuses[status] += n
		}
		errorCount += res.Errors
		deadlineErrors += res.DeadlineErrors
		canceledErrors += res.CanceledErrors
		otherErrors += res.OtherErrors
	}
	if len(all) == 0 {
		t.Fatal("load produced no requests")
	}
	slices.Sort(all)
	percentile := func(p float64) float64 { return float64(all[int(float64(len(all)-1)*p)]) / 1e6 }
	performanceWriteJSON(t, filepath.Join(output, "client.json"), map[string]any{
		"scenario": scenario, "clients": clients, "seconds": elapsed,
		"requests": len(all), "requests_per_second": float64(len(all)) / elapsed,
		"p50_ms": percentile(0.50), "p95_ms": percentile(0.95), "p99_ms": percentile(0.99),
		"statuses": statuses, "errors": errorCount,
		"deadline_errors": deadlineErrors, "canceled_errors": canceledErrors, "other_errors": otherErrors,
	})
}
