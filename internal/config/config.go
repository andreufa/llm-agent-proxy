package config

import (
	"errors"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	ListenAddr            string        // где слушаем
	UpstreamURL           string        // куда проксируем
	APIKey                string        // ключ апстрима (для Ollama можно любой)
	Model                 string        // модель по умолчанию
	ResponseHeaderTimeout time.Duration // ожидание заголовков апстрима (стрим без общего таймаута)
	PhoenixEndpoint       string        // OTLP-эндпоинт Phoenix
	TraceIDFile           string
	FixBareGlob           bool // чинить голые glob-пути в tool_calls до отдачи агенту
}

func Load() (*Config, error) {
	if err := godotenv.Load(); err != nil {
		log.Println(".env не найден, используются переменные из окружения")
	}

	cfg := &Config{
		ListenAddr:            getEnv("LISTEN_ADDR", ":8080"),
		UpstreamURL:           getEnv("UPSTREAM_URL", "https://api.deepseek.com"),
		APIKey:                os.Getenv("API_KEY"),
		Model:                 getEnv("MODEL", "deepseek-chat"),
		ResponseHeaderTimeout: 10 * time.Minute, // апстрим может долго думать до первых байт
		PhoenixEndpoint:       getEnv("PHOENIX_ENDPOINT", "localhost:4317"),
		TraceIDFile:           getEnv("TRACE_ID_FILE", "./check_trace/last_trace_id.txt"),
		FixBareGlob:           getBoolEnv("FIX_BARE_GLOB", true),
	}

	if cfg.APIKey == "" {
		return nil, errors.New("API_KEY не задан: заполните .env (см. .env.example)")
	}

	u, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, errors.New("UPSTREAM_URL не парсится: " + err.Error())
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("UPSTREAM_URL: scheme должен быть http или https, сейчас: " + u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("UPSTREAM_URL: отсутствует host")
	}
	cfg.UpstreamURL = strings.TrimRight(u.String(), "/")

	return cfg, nil
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// getBoolEnv читает флаг из окружения. Пусто/не задано — значение по
// умолчанию. Явные ложные значения (off/0/false/no) выключают флаг.
func getBoolEnv(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}
