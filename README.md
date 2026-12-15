# llm-agent-proxy
Локальный прокси для LLM-агентов, совместимый с OpenAI Chat Completions API. Принимает запросы на localhost:8080, пересылает их в DeepSeek и стримит ответ обратно через SSE — по мере поступления чанков, без буферизации.

## Цель проекта — точка контроля и наблюдаемости между агентом и провайдером. 
Прокси видит весь трафик независимо от клиента: агент может быть любой, телеметрия — единая. В перспективе через этот же хендлер идут ретрай, кеш и автовыбор моделей.

Наблюдаемость построена на двух внешних инструментах:

OpenTelemetry → Phoenix — прокси экспортирует трейсы и метрики каждого запроса (токены, TTFT, finish_reason) через OTLP в локальный Phoenix (localhost:4317). Запросы агента становятся трейсами с полной историей, а не строчками в терминале.
promptfoo — eval-кейсы гоняются через тот же прокси (OpenAI-совместимый провайдер с кастомным baseUrl), поэтому корректность ответов и реальные токены с латентностью измеряются на одном и том же проводе.

Особенность прокси: он сам склеивает последовательные вызовы одного разговора
в один трейс — даже если клиент ничего не знает о трассировке. Один вопрос
агента выглядит в Phoenix как одна ветка: ход модели → вызов инструмента →
ответ → следующий ход.

## Наблюдаемость и тесты
OpenTelemetry → Phoenix. Прокси экспортирует трейсы и метрики каждого запроса (токены, TTFT, finish_reason) через OTLP в локальный Phoenix (localhost:4317). Запросы агента становятся структурированными трейсами, а не строчками в терминале.

promptfoo. Eval-кейсы прогоняются через тот же прокси (OpenAI-совместимый провайдер с кастомным baseUrl), поэтому корректность ответов и реальные токены с латентностью измеряются на одном и том же проводе.

Codewhale. В конфиге ~/.codewhale/config.toml добавлен провайдер proxy с base_url = "http://localhost:8080/v1" — поэтому работает и интерактивный режим, и codewhale exec --provider proxy.
...
[providers.proxy]
kind = "openai-compatible"
base_url = "http://localhost:8080/v1"
api_key = "proxy-local"
model = "deepseek-chat"
...
### Склейка разговоров в один трейс

Агент не передаёт trace-контекст, поэтому прокси восстанавливает его сам:
история сообщений следующего запроса содержит историю предыдущего, и по
совпадению префикса вызовы связываются в цепочку. Атрибуты каждого спана:

- `session.id` — идентификатор разговора; Phoenix группирует трейсы на вкладке Sessions;
- `agent.step` — номер хода ReAct-цикла;
- `llm.model_name`, `llm.is_stream`, `llm.token_count.*` (в т.ч. `cache_hit`/`cache_miss`), `llm.finish_reason` — стандартные метрики хода.

### События инструментов

- `llm.tool_call` — что модель вызвала: `tool.name`, `tool.arguments`, `tool.call_id`.
- `llm.tool_result` — что вернул харнесс, привязка по `tool.call_id`; результат обрезается до 4 КБ.

Маркеры для фильтров:

- `agent.tool_search = true` — модель искала инструмент в каталоге (мета-ход);
- `agent.tool_search.found = false` — поиск ничего не вернул, ход потрачен впустую;
- `agent.tool_call_invalid = true` — модель сгенерировала невалидный JSON аргументов (харнесс вернул validation feedback).

Такой ход в Phoenix виден как: `llm.tool_call` с кривыми аргументами на одном спане,
`llm.tool_result` с текстом ошибки — на следующем, затем повторный корректный вызов.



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

В терминале прокси появится request: model=... stream=true (...), а после ответа — tokens: prompt=... completion=....

## Подключение агента
Прокси зарегистрирован в Codewhale как кастомный провайдер (proxy в ~/.codewhale/config.toml), ключ — proxy-local. Для интерактивной сессии через прокси:

powershell
$env:CODEWHALE_PROVIDER = "proxy"
codewhale
или разовая задача:
codewhale exec --provider proxy --model deepseek-chat "ваша задача"
Без переменной окружения Codewhale идёт в DeepSeek напрямую — прокси остаётся опциональным режимом.


## Структура
internal/proxy/      — обработчик, стриминг, отмена апстрима, склейка трейсов
internal/token/      — парсер SSE-потока и подсчёт токенов (CountSSE)
internal/config/     — чтение конфигурации из .env
internal/middleware/ — логирование запросов (statusRecorder с поддержкой Flush)
internal/server/     — HTTP-сервер и маршруты
internal/telemetry/  — инициализация OpenTelemetry (OTLP → Phoenix)