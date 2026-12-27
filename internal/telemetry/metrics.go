package telemetry

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	nativeHistogramBucketFactor     = 1.1
	nativeHistogramMaxBucketNumber  = 100
	nativeHistogramMinResetDuration = time.Hour
)

// PlayerStats summarizes managed Sonos player counts for health and metrics reporting.
type PlayerStats struct {
	Coordinators int `json:"coordinators"`
	Slaves       int `json:"slaves"`
	Disabled     int `json:"disabled"`
	Streaming    int `json:"streaming"`
}

// Shared lock-free collectors updated by httpstream and sonos packages.
// They are registered into each Server's dedicated registry rather than
// prometheus.DefaultRegisterer so tests remain isolated.
var (
	StreamRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "airsonos_http_stream_requests_total",
			Help: "Total HTTP requests received by AirSonos audio stream servers.",
		},
		[]string{"method", "status"},
	)
	StreamActiveConnections = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "airsonos_http_stream_active_connections",
			Help: "Number of active HTTP GET audio stream consumer connections.",
		},
	)
	StreamBytesWrittenTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "airsonos_http_stream_bytes_written_total",
			Help: "Total encoded audio bytes written into HTTP stream replay buffers.",
		},
	)
	StreamBytesSentTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "airsonos_http_stream_bytes_sent_total",
			Help: "Total encoded audio bytes sent to HTTP stream consumers.",
		},
	)
	StreamRangeRequestsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "airsonos_http_stream_range_requests_total",
			Help: "Total HTTP GET audio stream requests containing a valid Range header.",
		},
	)
	StreamBufferOverrunsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "airsonos_http_stream_buffer_overruns_total",
			Help: "Total times a slow HTTP audio stream reader fell behind the 2 MiB replay cache.",
		},
	)
	SOAPRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "airsonos_sonos_soap_requests_total",
			Help: "Total outbound UPnP SOAP HTTP requests to Sonos players.",
		},
		[]string{"action", "status"},
	)
	SOAPDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:                            "airsonos_sonos_soap_duration_seconds",
			Help:                            "Duration of outbound UPnP SOAP HTTP requests to Sonos players in seconds.",
			NativeHistogramBucketFactor:     nativeHistogramBucketFactor,
			NativeHistogramMaxBucketNumber:  nativeHistogramMaxBucketNumber,
			NativeHistogramMinResetDuration: nativeHistogramMinResetDuration,
		},
		[]string{"action"},
	)
	GENANotificationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "airsonos_sonos_gena_notifications_total",
			Help: "Total inbound UPnP GENA NOTIFY HTTP requests received from Sonos players.",
		},
		[]string{"status"},
	)
)

func sharedCollectors() []prometheus.Collector {
	return []prometheus.Collector{
		StreamRequestsTotal,
		StreamActiveConnections,
		StreamBytesWrittenTotal,
		StreamBytesSentTotal,
		StreamRangeRequestsTotal,
		StreamBufferOverrunsTotal,
		SOAPRequestsTotal,
		SOAPDurationSeconds,
		GENANotificationsTotal,
	}
}

// ObserveStreamRequest increments airsonos_http_stream_requests_total.
func ObserveStreamRequest(method, status string) {
	StreamRequestsTotal.WithLabelValues(method, status).Inc()
}

// IncStreamActiveConn increments airsonos_http_stream_active_connections.
func IncStreamActiveConn() {
	StreamActiveConnections.Inc()
}

// DecStreamActiveConn decrements airsonos_http_stream_active_connections.
func DecStreamActiveConn() {
	StreamActiveConnections.Dec()
}

// AddStreamBytesWritten adds n (> 0) to airsonos_http_stream_bytes_written_total.
func AddStreamBytesWritten(n int) {
	if n > 0 {
		StreamBytesWrittenTotal.Add(float64(n))
	}
}

// AddStreamBytesSent adds n (> 0) to airsonos_http_stream_bytes_sent_total.
func AddStreamBytesSent(n int) {
	if n > 0 {
		StreamBytesSentTotal.Add(float64(n))
	}
}

// IncStreamRangeRequest increments airsonos_http_stream_range_requests_total.
func IncStreamRangeRequest() {
	StreamRangeRequestsTotal.Inc()
}

// IncStreamBufferOverrun increments airsonos_http_stream_buffer_overruns_total.
func IncStreamBufferOverrun() {
	StreamBufferOverrunsTotal.Inc()
}

// ObserveSOAPRequest records an outbound UPnP SOAP HTTP request outcome and duration.
func ObserveSOAPRequest(action, status string, d time.Duration) {
	SOAPRequestsTotal.WithLabelValues(action, status).Inc()
	SOAPDurationSeconds.WithLabelValues(action).Observe(d.Seconds())
}

// ObserveGENANotify records an inbound UPnP GENA NOTIFY HTTP status.
func ObserveGENANotify(status string) {
	GENANotificationsTotal.WithLabelValues(status).Inc()
}
