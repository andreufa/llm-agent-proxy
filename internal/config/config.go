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
	// Полезно для унификации тестов и eval‑прогонов через promptfoo,
	// чтобы все запросы шли через одну и ту же модель.
	Model string

	// ResponseHeaderTimeout — таймаут ожидания заголовков ответа от апстрима.
	// Важен для стриминга: он ограничивает только время до начала потока токенов,
	// но не прерывает сам стриминг. Это позволяет корректно обрабатывать
	// долгие генерации без преждевременного разрыва соединения.
	ResponseHeaderTimeout time.Duration

	// PhoenixEndpoint — адрес OTLP‑коллектора Phoenix для экспорта OpenTelemetry.
	// Формат: host:port, например localhost:4317. Если не указан, телеметрия
	// не отправляется, но прокси продолжает работать. В Phoenix это поле
	// используется для группировки трейсов и анализа ReAct‑циклов.
	PhoenixEndpoint string

	// TraceIDFile — путь к файлу, куда прокси пишет trace_id корневого спана
	// после каждого запроса. Нужен для скриптов валидации (check_trace.ps1),
	// которые читают этот ID и проверяют дерево спанов в Phoenix.
	TraceIDFile string

	// FixBareGlob — включает/отключает автоматическую починку «голых» glob‑путей
	// в tool_calls (например, *.js → ./*.js). Критично для агентов, которые
	// генерируют пути без явных префиксов: без этой правки инструменты
	// (grep_files, find_files и т.п.) могут не найти файлы.
	FixBareGlob bool

	// ProxyAPIKey — внутренний ключ для проверки авторизации клиентов (Bearer).
	// Если задан, прокси отклоняет запросы без корректного Authorization: Bearer <key>.
	// Это защищает от случайного использования прокси из других машин в сети
	// и от несанкционированного расхода токенов апстрима.
	ProxyAPIKey string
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
		ProxyAPIKey:           getEnv("PROXY_API_KEY", ""),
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
