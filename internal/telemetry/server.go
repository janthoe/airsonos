package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ServerConfig configures the observability HTTP server serving /metrics and /healthz.
type ServerConfig struct {
	Addr        string
	Version     string
	HealthCheck func() (bool, PlayerStats)
	Logger      *slog.Logger
}

// Server exposes Prometheus /metrics and /healthz endpoints on a dedicated registry.
type Server struct {
	ln     net.Listener
	srv    *http.Server
	logger *slog.Logger
	done   chan struct{}
}

// NewServer binds cfg.Addr and starts serving /metrics and /healthz.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	version := cfg.Version
	if version == "" {
		version = "dev"
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(collectors.NewGoCollector()); err != nil {
		return nil, err
	}
	if err := reg.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})); err != nil {
		return nil, err
	}
	for _, c := range sharedCollectors() {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}

	httpRequestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "airsonos_http_requests_total",
			Help: "Total HTTP requests served by the AirSonos observability server.",
		},
		[]string{"handler", "method", "status"},
	)
	httpRequestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:                            "airsonos_http_request_duration_seconds",
			Help:                            "Duration of HTTP requests served by the AirSonos observability server in seconds.",
			NativeHistogramBucketFactor:     nativeHistogramBucketFactor,
			NativeHistogramMaxBucketNumber:  nativeHistogramMaxBucketNumber,
			NativeHistogramMinResetDuration: nativeHistogramMinResetDuration,
		},
		[]string{"handler", "method"},
	)
	buildInfo := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "airsonos_build_info",
			Help: "Build metadata for the running AirSonos binary.",
		},
		[]string{"version"},
	)
	buildInfo.WithLabelValues(version).Set(1)

	if err := reg.Register(httpRequestsTotal); err != nil {
		return nil, err
	}
	if err := reg.Register(httpRequestDuration); err != nil {
		return nil, err
	}
	if err := reg.Register(buildInfo); err != nil {
		return nil, err
	}
	if err := reg.Register(&playerStatsCollector{
		healthCheck: cfg.HealthCheck,
		playersDesc: prometheus.NewDesc(
			"airsonos_players",
			"Current number of Sonos S2 players managed by AirSonos, partitioned by role.",
			[]string{"role"},
			nil,
		),
		streamingDesc: prometheus.NewDesc(
			"airsonos_players_streaming",
			"Current number of Sonos S2 players actively in PLAYING state.",
			nil,
			nil,
		),
	}); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	mux.Handle("/metrics", instrumentHandler("/metrics", httpRequestsTotal, httpRequestDuration, metricsHandler))
	mux.Handle("/healthz", instrumentHandler("/healthz", httpRequestsTotal, httpRequestDuration, healthHandler(cfg.HealthCheck)))

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}

	s := &Server{
		ln: ln,
		srv: &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		},
		logger: cfg.Logger,
		done:   make(chan struct{}),
	}

	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("telemetry HTTP server error", "err", err)
		}
	}()

	return s, nil
}

// Addr returns the bound network address (useful when configured with port 0).
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// Close gracefully shuts down the observability HTTP server.
func (s *Server) Close(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	<-s.done
	return err
}

type healthResponse struct {
	Status       string `json:"status"`
	Coordinators int    `json:"coordinators,omitempty"`
	Slaves       int    `json:"slaves,omitempty"`
	Disabled     int    `json:"disabled,omitempty"`
	Streaming    int    `json:"streaming,omitempty"`
}

func healthHandler(check func() (bool, PlayerStats)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		ready := true
		var stats PlayerStats
		if check != nil {
			ready, stats = check()
		}

		w.Header().Set("Content-Type", "application/json")
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(healthResponse{Status: "starting"})
			}
			return
		}

		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(healthResponse{
				Status:       "ok",
				Coordinators: stats.Coordinators,
				Slaves:       stats.Slaves,
				Disabled:     stats.Disabled,
				Streaming:    stats.Streaming,
			})
		}
	}
}

type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func instrumentHandler(
	name string,
	requests *prometheus.CounterVec,
	duration *prometheus.HistogramVec,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		requests.WithLabelValues(name, r.Method, strconv.Itoa(sw.status)).Inc()
		duration.WithLabelValues(name, r.Method).Observe(time.Since(start).Seconds())
	})
}

type playerStatsCollector struct {
	healthCheck   func() (bool, PlayerStats)
	playersDesc   *prometheus.Desc
	streamingDesc *prometheus.Desc
}

func (c *playerStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.playersDesc
	ch <- c.streamingDesc
}

func (c *playerStatsCollector) Collect(ch chan<- prometheus.Metric) {
	var stats PlayerStats
	if c.healthCheck != nil {
		_, stats = c.healthCheck()
	}
	ch <- prometheus.MustNewConstMetric(c.playersDesc, prometheus.GaugeValue, float64(stats.Coordinators), "coordinator")
	ch <- prometheus.MustNewConstMetric(c.playersDesc, prometheus.GaugeValue, float64(stats.Slaves), "slave")
	ch <- prometheus.MustNewConstMetric(c.playersDesc, prometheus.GaugeValue, float64(stats.Disabled), "disabled")
	ch <- prometheus.MustNewConstMetric(c.streamingDesc, prometheus.GaugeValue, float64(stats.Streaming))
}
