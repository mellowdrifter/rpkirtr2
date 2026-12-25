package server

import (
	"context"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// BuildVersion and BuildCommit can be set at link time via -ldflags:
// -X github.com/mellowdrifter/rpkirtr2/internal/server.BuildVersion=vX.Y.Z
// -X github.com/mellowdrifter/rpkirtr2/internal/server.BuildCommit=<sha>
var (
	BuildVersion string
	BuildCommit  string
)

// BuildInfo returns the service version, short commit SHA, and Go runtime version.
func BuildInfo() (version, commit, goVersion string) {
	bi, _ := debug.ReadBuildInfo()
	version = BuildVersion
	commit = BuildCommit

	if version == "" && bi != nil && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version
	}
	if commit == "" && bi != nil {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				if len(s.Value) > 7 {
					commit = s.Value[:7]
				} else {
					commit = s.Value
				}
				break
			}
		}
	}
	if version == "" {
		version = "dev"
	}
	if commit == "" {
		commit = "unknown"
	}
	return version, commit, runtime.Version()
}

type metricsServer struct {
	httpServer *http.Server
	listener   net.Listener
}

func (ms *metricsServer) shutdown(ctx context.Context) error {
	if ms == nil || ms.httpServer == nil {
		return nil
	}
	return ms.httpServer.Shutdown(ctx)
}

func newMetricsServer(addr string, s *Server) (*metricsServer, error) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	ver, commit, goVer := BuildInfo()
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "build_info",
		Help: "A metric with a constant '1' value labeled by version, commit, and go_version.",
		ConstLabels: prometheus.Labels{
			"service":    "rpkirtr2",
			"version":    ver,
			"commit":     commit,
			"go_version": goVer,
		},
	})
	buildInfo.Set(1)
	reg.MustRegister(buildInfo)

	if s != nil {
		reg.MustRegister(newRPKIRTRCollector(s))
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	httpSrv := &http.Server{
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	ms := &metricsServer{httpServer: httpSrv, listener: ln}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			if s != nil && s.logger != nil {
				s.logger.Errorf("metrics server error: %v", err)
			}
		}
	}()
	return ms, nil
}

func (s *Server) startMetricsServer() {
	addr := strings.TrimSpace(s.cfg.MetricsAddr)
	if addr == "" || strings.EqualFold(addr, "off") {
		return
	}
	ms, err := newMetricsServer(addr, s)
	if err != nil {
		s.logger.Warnf("metrics server disabled (%s): %v", addr, err)
		return
	}
	s.stateMu.Lock()
	if s.shuttingDown.Load() {
		s.stateMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = ms.shutdown(ctx)
		cancel()
		return
	}
	s.metricsSrv = ms
	s.stateMu.Unlock()
	s.logger.Infof("Metrics server listening on %s", ms.listener.Addr().String())
}

type rpkirtrCollector struct {
	srv                *Server
	roasTotal          *prometheus.Desc
	aspasTotal         *prometheus.Desc
	clientsConnected   *prometheus.Desc
	serialNumber      *prometheus.Desc
	lastUpdateTS      *prometheus.Desc
	lastRefreshTS     *prometheus.Desc
	upstreamUp        *prometheus.Desc
	upstreamLastFetch *prometheus.Desc
}

func newRPKIRTRCollector(srv *Server) *rpkirtrCollector {
	return &rpkirtrCollector{
		srv: srv,
		roasTotal: prometheus.NewDesc(
			"rpkirtr_roas_total",
			"Total number of validated ROAs currently loaded in cache.",
			nil, nil,
		),
		aspasTotal: prometheus.NewDesc(
			"rpkirtr_aspas_total",
			"Total number of validated ASPAs currently loaded in cache.",
			nil, nil,
		),
		clientsConnected: prometheus.NewDesc(
			"rpkirtr_clients_connected",
			"Number of RTR clients currently connected.",
			nil, nil,
		),
		serialNumber: prometheus.NewDesc(
			"rpkirtr_serial_number",
			"Current RTR cache serial number.",
			nil, nil,
		),
		lastUpdateTS: prometheus.NewDesc(
			"rpkirtr_last_update_timestamp_seconds",
			"Unix timestamp of the last cache diff update.",
			nil, nil,
		),
		lastRefreshTS: prometheus.NewDesc(
			"rpkirtr_last_refresh_timestamp_seconds",
			"Unix timestamp of the last successful upstream cache refresh (even when no diffs occurred).",
			nil, nil,
		),
		upstreamUp: prometheus.NewDesc(
			"rpkirtr_upstream_up",
			"Whether the last fetch from the configured upstream URL succeeded (1 = ok, 0 = failed).",
			[]string{"type", "url"}, nil,
		),
		upstreamLastFetch: prometheus.NewDesc(
			"rpkirtr_upstream_last_fetch_timestamp_seconds",
			"Unix timestamp of the last fetch attempt from the configured upstream URL.",
			[]string{"type", "url"}, nil,
		),
	}
}

func (c *rpkirtrCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.roasTotal
	ch <- c.aspasTotal
	ch <- c.clientsConnected
	ch <- c.serialNumber
	ch <- c.lastUpdateTS
	ch <- c.lastRefreshTS
	ch <- c.upstreamUp
	ch <- c.upstreamLastFetch
}

func (c *rpkirtrCollector) Collect(ch chan<- prometheus.Metric) {
	state := c.srv.cache.getState()

	c.srv.clientsMu.RLock()
	clientCount := float64(len(c.srv.clients))
	c.srv.clientsMu.RUnlock()

	var lastUpdate float64
	if !state.lastUpdate.IsZero() {
		lastUpdate = float64(state.lastUpdate.Unix())
	}
	var lastRefresh float64
	if !state.lastRefresh.IsZero() {
		lastRefresh = float64(state.lastRefresh.Unix())
	}

	ch <- prometheus.MustNewConstMetric(c.roasTotal, prometheus.GaugeValue, float64(len(state.roas)))
	ch <- prometheus.MustNewConstMetric(c.aspasTotal, prometheus.GaugeValue, float64(len(state.aspas)))
	ch <- prometheus.MustNewConstMetric(c.clientsConnected, prometheus.GaugeValue, clientCount)
	ch <- prometheus.MustNewConstMetric(c.serialNumber, prometheus.GaugeValue, float64(state.serial))
	ch <- prometheus.MustNewConstMetric(c.lastUpdateTS, prometheus.GaugeValue, lastUpdate)
	ch <- prometheus.MustNewConstMetric(c.lastRefreshTS, prometheus.GaugeValue, lastRefresh)

	c.srv.upstreamsMu.RLock()
	for key, st := range c.srv.upstreams {
		var up float64
		if st.LastFetchSuccess {
			up = 1
		}
		var fetchTS float64
		if !st.LastFetchTime.IsZero() {
			fetchTS = float64(st.LastFetchTime.Unix())
		}
		ch <- prometheus.MustNewConstMetric(c.upstreamUp, prometheus.GaugeValue, up, key.kind, key.url)
		ch <- prometheus.MustNewConstMetric(c.upstreamLastFetch, prometheus.GaugeValue, fetchTS, key.kind, key.url)
	}
	c.srv.upstreamsMu.RUnlock()
}
