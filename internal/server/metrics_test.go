package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mellowdrifter/rpkirtr2/internal/config"
	"github.com/mellowdrifter/rpkirtr2/internal/logging"
)

func TestRpkirtrMetricsEndpoint(t *testing.T) {
	srv := New(&config.Config{}, logging.New("error"))
	srv.LoadROAs([]ROA{{ASN: 64533}})
	srv.upstreams[upstreamKey{kind: "roa", url: "https://example.invalid/vrps.json"}] = &UpstreamStatus{
		LastFetchSuccess: true,
		LastFetchTime:    time.Unix(1700000000, 0),
	}

	ms, err := newMetricsServer("127.0.0.1:0", srv)
	if err != nil {
		t.Fatalf("newMetricsServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ms.shutdown(ctx)
	}()

	addr := ms.listener.Addr().String()
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /healthz, got %d", resp.StatusCode)
	}

	resp, err = http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	body := string(b)

	want := []string{
		`build_info{`,
		`service="rpkirtr2"`,
		`rpkirtr_roas_total 1`,
		`rpkirtr_clients_connected 0`,
		`rpkirtr_serial_number 1`,
		`rpkirtr_last_update_timestamp_seconds`,
		`rpkirtr_upstream_up{type="roa",url="https://example.invalid/vrps.json"} 1`,
		`rpkirtr_upstream_last_fetch_timestamp_seconds{type="roa",url="https://example.invalid/vrps.json"} 1.7e+09`,
	}
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("expected /metrics output to contain %q\nbody:\n%s", s, body)
		}
	}
}

func TestRpkirtrMetricsLastRefreshAdvancesWithoutDiff(t *testing.T) {
	srv := New(&config.Config{}, logging.New("error"))
	srv.LoadROAs([]ROA{{ASN: 64533}})

	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	srv.lock()
	srv.cache.lastUpdate = oldTime
	srv.cache.lastRefresh = oldTime
	srv.unlock()

	srv.UpdateROAs([]ROA{{ASN: 64533}}) // identical ROAs -> hasDiff == false

	state := srv.cache.getState()
	if !state.lastRefresh.After(oldTime) {
		t.Fatalf("expected lastRefresh to advance past %v, got %v", oldTime, state.lastRefresh)
	}
	if !state.lastUpdate.Equal(oldTime) {
		t.Fatalf("expected lastUpdate to stay %v on no-diff refresh, got %v", oldTime, state.lastUpdate)
	}
	if state.serial != 1 {
		t.Fatalf("expected serial to remain 1 on no-diff refresh, got %d", state.serial)
	}

	ms, err := newMetricsServer("127.0.0.1:0", srv)
	if err != nil {
		t.Fatalf("newMetricsServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ms.shutdown(ctx)
	}()

	resp, err := http.Get("http://" + ms.listener.Addr().String() + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	if !strings.Contains(string(b), "rpkirtr_last_refresh_timestamp_seconds") {
		t.Errorf("expected /metrics to contain rpkirtr_last_refresh_timestamp_seconds")
	}
}

func TestStopMetricsServerConcurrentWithStart(t *testing.T) {
	for i := 0; i < 20; i++ {
		srv := New(&config.Config{MetricsAddr: "127.0.0.1:0"}, logging.New("error"))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv.startMetricsServer()
		}()
		go func() {
			defer wg.Done()
			_ = srv.Stop(time.Second)
		}()
		wg.Wait()

		srv.stateMu.Lock()
		ms := srv.metricsSrv
		srv.stateMu.Unlock()
		if ms != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = ms.shutdown(ctx)
			cancel()
			t.Fatalf("iteration %d: metricsSrv remained non-nil after concurrent start/stop", i)
		}
	}
}

func TestRpkirtrMetricsSharedROAAndASPAUpstreamURL(t *testing.T) {
	const sharedURL = "https://example.invalid/shared.json"
	srv := New(&config.Config{}, logging.New("error"))
	srv.upstreams[upstreamKey{kind: "roa", url: sharedURL}] = &UpstreamStatus{
		LastFetchSuccess: true,
		LastFetchTime:    time.Unix(1700000000, 0),
	}
	srv.upstreams[upstreamKey{kind: "aspa", url: sharedURL}] = &UpstreamStatus{
		LastFetchSuccess: false,
		LastFetchTime:    time.Unix(1700000100, 0),
		ErrorMessage:     "boom",
	}

	ms, err := newMetricsServer("127.0.0.1:0", srv)
	if err != nil {
		t.Fatalf("newMetricsServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ms.shutdown(ctx)
	}()

	resp, err := http.Get("http://" + ms.listener.Addr().String() + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	body := string(b)

	want := []string{
		`rpkirtr_upstream_up{type="roa",url="https://example.invalid/shared.json"} 1`,
		`rpkirtr_upstream_up{type="aspa",url="https://example.invalid/shared.json"} 0`,
		`rpkirtr_upstream_last_fetch_timestamp_seconds{type="roa",url="https://example.invalid/shared.json"} 1.7e+09`,
		`rpkirtr_upstream_last_fetch_timestamp_seconds{type="aspa",url="https://example.invalid/shared.json"} 1.7000001e+09`,
	}
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("expected /metrics output to contain %q\nbody:\n%s", s, body)
		}
	}
}
