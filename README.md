# llm-agent-proxy
Локальный прокси для LLM-агентов, совместимый с OpenAI Chat Completions API. Принимает запросы на localhost:8080, пересылает их в DeepSeek и стримит ответ обратно через SSE — по мере поступления чанков, без буферизации.

## Цель проекта — точка контроля и наблюдаемости между агентом и провайдером. 
Прокси видит весь трафик независимо от клиента: агент может быть любой, телеметрия — единая. В перспективе через этот же хендлер идут ретрай, кеш и автовыбор моделей.

Наблюдаемость построена на двух внешних инструментах:

OpenTelemetry → Phoenix — прокси экспортирует трейсы и метрики каждого запроса (токены, TTFT, finish_reason) через OTLP в локальный Phoenix (localhost:4317). Запросы агента становятся трейсами с полной историей, а не строчками в терминале.
promptfoo — eval-кейсы гоняются через тот же прокси (OpenAI-совместимый провайдер с кастомным baseUrl), поэтому корректность ответов и реальные токены с латентностью измеряются на одном и том же проводе.
## Возможности
Прозрачный прокси — POST /v1/chat/completions с любой модели, тело не трогается.
Стриминг SSE — чанки отдаются клиенту сразу (http.Flusher), а не в конце.
Подсчёт токенов — параллельный tee-парсер (internal/token): реальные цифры из usage апстрима либо оценка по рунам с пометкой estimated=true.
Отмена апстрима — при отвале клиента запрос к провайдеру прерывается через context, токены не сжигаются.
Логирование через middleware — метод, путь, статус, размер ответа, длительность.
OpenTelemetry — спаны и метрики, экспорт в Phoenix по OTLP.
Совместимость с promptfoo — eval-прогоны идут через прокси с уже готовой телеметрией.


## Запуск
Нужен Go 1.27+. Настройки читаются из .env (см. .env.example):

LISTEN_ADDR=:8080
UPSTREAM_URL=https://api.deepseek.com
API_KEY=sk-...
MODEL=deepseek-chat
powershell
go run .
## Быстрая проверка без агента — стрим curl-ом:

powershell
curl.exe -N http://localhost:8080/v1/chat/completions -H "Content-Type: application/json" --data-binary "@stream.json"
В PowerShell curl — это алиас на Invoke-WebRequest, поэтому используем curl.exe — реальный curl из Windows 10+.

В терминале прокси появится request: model=... stream=true (...), а после ответа — tokens: prompt=... completion=....

## Подключение агента
Прокси зарегистрирован в Codewhale как кастомный провайдер (proxy в ~/.codewhale/config.toml), ключ — proxy-local. Для интерактивной сессии через прокси:

powershell
$env:CODEWHALE_PROVIDER = "proxy"
codewhale
или разовая задача:

powershell
codewhale exec --provider proxy --model deepseek-chat "ваша задача"
Без переменной окружения Codewhale идёт в DeepSeek напрямую — прокси остаётся опциональным режимом.


## Структура
internal/proxy/   — обработчик, стриминг, отмена апстрима
internal/token/   — парсер SSE-потока и подсчёт токенов (CountSSE)
internal/config/  — чтение конфигурации из .env
middleware/       — логирование запросов (statusRecorder с поддержкой Flush)