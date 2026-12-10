package driver

// Live-router transport benchmarks: reference-only performance comparison of
// the two RouterOS management transports (ssh vs api). Guarded — every test
// here skips unless MIKROTIK_HOST and MIKROTIK_USER are set (plus
// MIKROTIK_PASSWORD / MIKROTIK_SSH_KEY as the driver would need), so the
// hermetic `go test ./...` run never touches a router.
//
// Run against the live router:
//
//	MIKROTIK_HOST=10.0.1.1 MIKROTIK_USER=csi MIKROTIK_PASSWORD=... \
//	  go test ./driver -run 'TestRouterTransport' -bench BenchmarkRouterTransport -benchtime=500x -timeout 30m
//
// All router commands used here are read-only prints; nothing is mutated.

import (
	"context"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"
)

// benchCommand is the read-only command used for the warm-connection latency
// measurements: small, stable output, identical on both transports.
const benchCommand = "/system/resource/print"

// benchFilterCommand is a driver-shaped filter query (the shape targets.go
// uses against /disk). It matches nothing on either transport, but exercises
// the API transport's CLI→API word tokenizer (where k=v → ?k=v) end-to-end.
const benchFilterCommand = `/disk/print detail where slot="bench-perf-nonexistent"`

// liveRouterConfig returns a Config for the guarded live-router benchmarks,
// skipping the test when the router credential env vars are not set.
func liveRouterConfig(tb testing.TB, transport string) *Config {
	tb.Helper()
	host := os.Getenv("MIKROTIK_HOST")
	user := os.Getenv("MIKROTIK_USER")
	if host == "" || user == "" {
		tb.Skipf("set MIKROTIK_HOST and MIKROTIK_USER to run live-router transport benchmarks")
	}
	cfg := &Config{
		Transport:  transport,
		Host:       host,
		User:       user,
		Port:       defaultSSHPort,
		Password:   os.Getenv("MIKROTIK_PASSWORD"),
		SSHKeyFile: os.Getenv("MIKROTIK_SSH_KEY"),
	}
	if p := os.Getenv("MIKROTIK_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 {
			cfg.Port = n
		}
	}
	return cfg
}

// BenchmarkRouterTransportWarm measures warm-connection per-command latency:
// b.N sequential Run calls over one persistent connection — the steady-state
// path every driver operation rides on. Includes the API transport's
// tokenize/render overhead vs plain SSH exec.
func BenchmarkRouterTransportWarm(b *testing.B) {
	for _, kind := range []string{TransportSSH, TransportAPI} {
		b.Run(kind, func(b *testing.B) {
			cfg := liveRouterConfig(b, kind)
			client := NewMikrotikClient(NewConfigHolder(cfg))
			defer client.Close()
			ctx := context.Background()

			durations := make([]time.Duration, 0, b.N)
			var total time.Duration
			for i := 0; i < b.N; i++ {
				start := time.Now()
				if _, err := client.Run(ctx, benchCommand); err != nil {
					b.Fatalf("transport %s: %v", kind, err)
				}
				d := time.Since(start)
				durations = append(durations, d)
				total += d
			}
			logLatencyStats(b, kind, benchCommand, durations, total)
		})
	}
}

// TestRouterTransportColdConnect measures connection establishment cost per
// transport (TCP + SSH handshake/auth vs API login) plus the first command:
// each sample uses a fresh client, paced at dialMinInterval to stay under the
// router's auth throttle (same pacing the driver enforces).
func TestRouterTransportColdConnect(t *testing.T) {
	const samples = 10
	for _, kind := range []string{TransportSSH, TransportAPI} {
		cfg := liveRouterConfig(t, kind)
		durations := make([]time.Duration, 0, samples)
		for i := 0; i < samples; i++ {
			if i > 0 {
				time.Sleep(dialMinInterval)
			}
			client := NewMikrotikClient(NewConfigHolder(cfg))
			start := time.Now()
			_, err := client.Run(context.Background(), benchCommand)
			d := time.Since(start)
			client.Close()
			if err != nil {
				t.Fatalf("transport %s cold connect: %v", kind, err)
			}
			durations = append(durations, d)
		}
		var total time.Duration
		for _, d := range durations {
			total += d
		}
		logLatencyStats(t, kind, "cold connect + first command", durations, total)
	}
}

// TestRouterTransportBurst measures back-to-back throughput on a warm
// connection using a driver-shaped filter query, and reports any command
// errors (throttle / degradation check).
func TestRouterTransportBurst(t *testing.T) {
	const commands = 100
	for _, kind := range []string{TransportSSH, TransportAPI} {
		cfg := liveRouterConfig(t, kind)
		client := NewMikrotikClient(NewConfigHolder(cfg))
		ctx := context.Background()
		if _, err := client.Run(ctx, benchCommand); err != nil {
			t.Fatalf("transport %s warmup: %v", kind, err)
		}

		durations := make([]time.Duration, 0, commands)
		var total time.Duration
		errs := 0
		for i := 0; i < commands; i++ {
			start := time.Now()
			_, err := client.Run(ctx, benchFilterCommand)
			d := time.Since(start)
			durations = append(durations, d)
			total += d
			if err != nil {
				errs++
				t.Logf("transport %s burst command %d failed: %v", kind, i, err)
			}
		}
		if errs > 0 {
			t.Errorf("transport %s: %d/%d burst commands failed", kind, errs, commands)
		}
		logLatencyStats(t, kind, "burst "+benchFilterCommand, durations, total)
		client.Close()
	}
}

// logLatencyStats reports mean/p50/p95/p99/max and throughput for a sample of
// per-command durations.
func logLatencyStats(tb testing.TB, kind, what string, durations []time.Duration, total time.Duration) {
	if len(durations) == 0 || total <= 0 {
		return
	}
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	pct := func(p float64) time.Duration {
		return sorted[int(float64(len(sorted)-1)*p)]
	}
	mean := total / time.Duration(len(durations))
	tb.Logf("%s [%s]: n=%d mean=%v p50=%v p95=%v p99=%v max=%v (%.1f cmd/s)",
		kind, what, len(durations), mean,
		pct(0.50), pct(0.95), pct(0.99), sorted[len(sorted)-1],
		float64(len(durations))/total.Seconds())
}
