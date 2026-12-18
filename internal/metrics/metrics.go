// Package metrics — счётчики Prometheus прокси.
//
// Метрики образуют production-слой наблюдаемости, которого нет у шлюзов
// вроде LiteLLM: они показывают работу интерсептора, а не только проход трафика.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var (
	// Requests — все запросы к прокси с разбивкой по стримовости и исходу.
	Requests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_requests_total",
			Help: "Chat completions requests handled by proxy",
		},
		[]string{"stream", "status"},
	)

	// RequestDuration — полное время обработки запроса хендлером.
	RequestDuration = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "proxy_request_duration_seconds",
			Help:    "Total handler duration",
			Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60},
		},
	)

	// UpstreamLatency — время до первого байта от апстрима (TTFB).
	// Для стрима это ttft из SSE-фиксера, для не-стрима — время до заголовков.
	UpstreamLatency = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "upstream_ttfb_seconds",
			Help:    "Time to first byte from upstream",
			Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10},
		},
	)

	// ToolfixRepaired — сколько голых glob реально починено в аргументах
	// tool_calls. Инкрементируется только при фактической замене —
	// это метрика ценности интерсептора.
	ToolfixRepaired = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "toolfix_repaired_total",
			Help: "Bare globs repaired in tool_call arguments",
		},
	)
)

func init() {
	prometheus.MustRegister(Requests, RequestDuration, UpstreamLatency, ToolfixRepaired)
}
