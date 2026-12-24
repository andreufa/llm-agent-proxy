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
	// ListenAddr — адрес и порт, на котором прокси принимает запросы.
	ListenAddr string

	// UpstreamURL — базовый URL апстрим‑провайдера (DeepSeek, Ollama и т.п.).
	// Сюда прокси перенаправляет запросы к LLM. Для Ollama обычно
	// http://localhost:11434; для DeepSeek — https://api.deepseek.com.
	UpstreamURL string

	// APIKey — ключ доступа к апстрим‑LLM. Обязателен для запуска.
	// В случае с локальным Ollama можно указать любую непустую строку —
	// Ollama её не проверяет, но прокси требует наличие ключа.
	APIKey string

	// Model — имя модели по умолчанию, если клиент не передаёт её явно.
	Model string

	// ResponseHeaderTimeout — таймаут ожидания заголовков ответа от апстрима.
	// Важен для стриминга: он ограничивает только время до начала потока токенов,
	// но не прерывает сам стриминг. Это позволяет корректно обрабатывать
	// долгие генерации без преждевременного разрыва соединения.
	ResponseHeaderTimeout time.Duration

	// PhoenixEndpoint — адрес OTLP‑коллектора Phoenix для экспорта OpenTelemetry.
	// Формат: host:port, например localhost:4317. Если коллектор недоступен,
	// прокси продолжает работать без экспорта трейсов.
	PhoenixEndpoint string

	// StitchTraces — включает склейку ходов ReAct-цикла в один трейс:
	// следующий запрос продолжает трейс предыдущего (дочерний спан).
	// По умолчанию выключено — каждый запрос остаётся отдельным корневым трейсом.
	StitchTraces bool

	// TraceIDFile — путь к файлу, куда прокси пишет trace_id корневого спана
	// после каждого запроса. Нужен скрипту валидации check_trace.ps1.
	TraceIDFile string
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
		StitchTraces:          getBoolEnv("STITCH_TRACES", false),
		TraceIDFile:           getEnv("TRACE_ID_FILE", "./last_trace_id.txt"),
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
