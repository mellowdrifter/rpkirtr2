package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mellowdrifter/rpkirtr2/internal/config"
	"github.com/mellowdrifter/rpkirtr2/internal/logging"
)

func TestRpkirtrMetricsEndpoint(t *testing.T) {
	srv := New(&config.Config{}, logging.New("error"))
	srv.LoadROAs([]ROA{{ASN: 64533}})
	srv.upstreams["https://example.invalid/vrps.json"] = &UpstreamStatus{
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
		`rpkirtr_upstream_up{url="https://example.invalid/vrps.json"} 1`,
		`rpkirtr_upstream_last_fetch_timestamp_seconds{url="https://example.invalid/vrps.json"} 1.7e+09`,
	}
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("expected /metrics output to contain %q\nbody:\n%s", s, body)
		}
	}
}
