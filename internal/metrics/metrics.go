// internal/metrics/metrics.go
package metrics

import "github.com/prometheus/client_golang/prometheus"

var (
	Requests = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "proxy_requests_total"},
		[]string{"stream", "status"},
	)
	ToolfixRepaired = prometheus.NewCounter(
		prometheus.CounterOpts{Name: "toolfix_repaired_total"},
	)
	UpstreamLatency = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "upstream_ttfb_seconds",
			Help:    "Time to first byte from upstream",
			Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10},
		},
	)
)

func init() {
	prometheus.MustRegister(Requests, ToolfixRepaired, UpstreamLatency)
}
