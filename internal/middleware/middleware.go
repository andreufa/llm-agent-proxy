package middleware

import (
	"log"
	"net/http"
	"time"
)

// statusRecorder запоминает статус ответа — в стандартном
// ResponseWriter его после WriteHeader уже не прочитать.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Flush делегирует реальному ResponseWriter — без него
// streamResponse не найдёт Flusher и оборвёт SSE-поток.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap открывает доступ к реальному ResponseWriter для http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Logging логирует каждый входящий запрос: метод, путь, статус, длительность, размер.
func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		log.Printf("%s %s -> %d (%d bytes, %v)",
			r.Method, r.URL.Path, rec.status, rec.bytes, time.Since(start))
	})
}
