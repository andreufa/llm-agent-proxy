# llm-agent-proxy

Локальный прокси для LLM-агентов, совместимый с OpenAI Chat Completions API. Принимает запросы на `localhost:8080`, пересылает их в DeepSeek и стримит ответ обратно через SSE — по мере поступления чанков, без буферизации.

## Что делает

Прокси — точка контроля и наблюдаемости между агентом и провайдером. Он видит весь трафик независимо от клиента: агент может быть любой, телеметрия — единая. Кроме наблюдения, прокси умеет править ответы на лету — чинить заведомо ошибочные аргументы tool_calls (см. «Починка ошибок LLM в tool_calls»). В перспективе через этот же хендлер пойдут ретрай, кеш и автовыбор моделей.

## Наблюдаемость

- **OpenTelemetry → Phoenix.** Прокси экспортирует трейсы каждого запроса через OTLP/gRPC в локальный Phoenix (по умолчанию `localhost:4317`). В трейс попадают токены, TTFT, `finish_reason` и события tool-вызовов — запросы агента становятся структурой с историей, а не строчками в терминале. Отдельные OTel-метрики (counters/histograms) пока не подключены — под них зарезервирован `internal/proxy/metrics.go`.
- **promptfoo.** Eval-кейсы гоняются через тот же прокси (OpenAI-совместимый провайдер с кастомным `baseUrl`), поэтому корректность ответов и реальные токены с латентностью измеряются на одном и том же проводе.

Особенность прокси: он сам склеивает последовательные вызовы одного разговора в один трейс — даже если клиент ничего не знает о трассировке. Один вопрос агента выглядит в Phoenix как одна ветка: ход модели → вызов инструмента → ответ → следующий ход.

## Склейка разговоров в один трейс

Агент не передаёт trace-контекст, поэтому прокси восстанавливает его сам: история сообщений следующего запроса содержит историю предыдущего, и по совпадению префикса вызовы связываются в цепочку — каждый следующий ход становится дочерним спаном прошлого хода в том же трейсе (ход модели → вызов инструмента → ответ → следующий ход). При сравнении префикса `reasoning_content` игнорируется, а ключи JSON канонизируются — иначе thinking-модель (deepseek-v4-pro) переписывает `reasoning_content` между ходами и байтовый префикс расходится.

Атрибуты каждого спана (имена — OpenInference, Phoenix показывает их в панели LLM-спанов):

- `session.id` — идентификатор цикла разговора; Phoenix группирует трейсы на вкладке Sessions;
- `agent.step` — номер хода ReAct-цикла;
- `llm.model_name`, `llm.is_stream` — модель и режим;
- `llm.token_count.*` — `prompt`, `completion`, `total`, `cache_hit`, `cache_miss`, `cache_hit_pct`, `estimated`;
- `llm.finish_reason`, `llm.chunks`, `llm.ttft_ms` — итоги хода;
- `llm.tools.invoked` — имена вызванных инструментов.

### События инструментов

- `llm.tool_call` — что модель вызвала: `tool.name`, `tool.arguments`, `tool.call_id`.
- `llm.tool_result` — что вернул харнесс, привязка по `tool.call_id`; результат обрезается до 4 КБ.

Маркеры для фильтров:

- `agent.tool_search = true` (и `agent.tool_search.query`) — модель искала инструмент в каталоге (мета-ход);
- `agent.tool_search.found = false` — поиск ничего не вернул, ход потрачен впустую;
- `agent.tool_call_invalid = true` — модель сгенерировала невалидный JSON аргументов (харнесс вернул validation feedback).

Подозрительные аргументы размечаются отдельно:

- событие `proxy.tool_call.suspect` на каждый подозрительный вызов: `tool.name`, `field`, `value`, `reason`;
- `reason = "bare_glob"` — голый glob-путь (`*.js` без `/`, `./` или `../`) в поле-пути;
- `reason = "null_byte"` — нулевой байт в любом строковом поле;
- счётчик `proxy.suspect_tool_calls` — число подозрительных вызовов на спане, для быстрого фильтра.

Голый glob прокси теперь ещё и чинит до отдачи агенту — см. «Починка ошибок LLM в tool_calls».

Если история следующего хода разошлась с прошлым запросом байт в байт, на спан добавляются `agent.prefix_divergence_at`, `agent.prefix_prev_len`, `agent.prefix_divergence_context` и событие `llm.prefix_divergence` — видно, где именно префикс перестал совпадать.

Такой ход в Phoenix виден как: `llm.tool_call` с кривыми аргументами на одном спане, `llm.tool_result` с текстом ошибки — на следующем, затем повторный корректный вызов.

## Починка ошибок LLM в tool_calls

Прокси умеет не только наблюдать, но и править аргументы tool_calls до того, как ответ уйдёт агенту. Сейчас это одно правило — голый glob в поле-пути.

- `*.js`, `**/*.go`, `[ab].js` без префикса `/`, `./`, `../` получают `./`: `*.js` → `./*.js`, `src/**/*.go` → `./src/**/*.go`.
- Правило рекурсивное: работает в любых вложенных объектах и элементах массивов, но только в полях-путях (`path`, `file`, `glob`, `include`, `exclude`, `query`, `extensions`, `directory`, `dir`, `folder`). Поле `pattern` не трогаем — у `grep_files` это regex.
- Чинится только голый glob; null-байты по-прежнему только размечаются — автоматически исправить их не из чего.

Работает и в стриме, и в не-стриме. В стриме буферизуются только дельты `tool_calls` (текст и `reasoning_content` идут сразу, без задержки). Учёт токенов и событие `llm.tool_call` отражают исходный ответ модели, а исправленные аргументы получает только агент.

В трейсе починка видна так:

- атрибут `agent.tool_call_repaired = true` и `agent.tool_call_repaired_note` («tool.field: "старое" → "новое"»);
- событие `proxy.tool_call.repaired` на каждую починку: `tool.name`, `field`, `value` (исходное), `fixed` (исправленное), `reason`.

Управление — `FIX_BARE_GLOB` (по умолчанию `on`). `off` возвращает прокси в режим чистого passthrough: трафик не меняется.

### Проверка починки с mock-апстримом

Чтобы не зависеть от реального DeepSeek, есть `mock_upstream.ps1`: он отдаёт фиксированный SSE-ответ с `grep_files` и голым `*.js` в `include`.

1. Мок (терминал 1):

   ```powershell
   pwsh -File mock_upstream.ps1 -Port 19999
   ```

2. Прокси против мока (терминал 2):

   ```powershell
   $env:API_KEY='test'
   $env:UPSTREAM_URL='http://localhost:19999'
   $env:LISTEN_ADDR=':18080'
   $env:FIX_BARE_GLOB='on'
   go run .
   ```

3. Запрос (терминал 3):

   ```powershell
   curl.exe -s -N -X POST http://localhost:18080/v1/chat/completions -H "Content-Type: application/json" -d '{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}'
   ```

Ожидание: в стриме у `grep_files` аргументы `{"include":["./*.js"],"pattern":"TODO"}` — голый `*.js` стал `./*.js`. С `FIX_BARE_GLOB=off` вернётся исходный `*.js`.

## Запуск

Нужен Go 1.27+. Настройки читаются из `.env` (см. `.env.example`):

```text
LISTEN_ADDR=:8080                       # где слушаем (по умолчанию :8080)
UPSTREAM_URL=https://api.deepseek.com   # куда проксируем
API_KEY=sk-...                          # ключ апстрима (обязателен)
MODEL=deepseek-chat                     # модель по умолчанию
PHOENIX_ENDPOINT=localhost:4317         # OTLP-эндпоинт Phoenix (необязателен)
FIX_BARE_GLOB=on                       # чинить голые glob в tool_calls (on/off, по умолчанию on)
```

`API_KEY` обязателен — без него прокси не стартует. Для локальной Ollama `UPSTREAM_URL=http://localhost:11434`, а `API_KEY` можно вписать любую строку.

```powershell
go run .
```

### Запуск Phoenix

Трейсы уходят в Phoenix по OTLP/gRPC на порт `4317` (переменная `PHOENIX_ENDPOINT`). Локально Phoenix поднимается одним контейнером:

```powershell
docker run -p 6006:6006 -p 4317:4317 -i -t arizephoenix/phoenix:latest
```

- веб-интерфейс — <http://localhost:6006>;
- OTLP/gRPC-коллектор — `localhost:4317`.

Прокси помечает трейсы атрибутом `openinference.project.name = "llm-agent-proxy"`, поэтому в Phoenix проект появится автоматически. Phoenix при старте прокси не обязателен: если он недоступен, в логе появится `telemetry disabled: ...`, прокси продолжит работать, а экспортёр будет молча ретраить в фоне.

### Быстрая проверка без агента — стрим curl-ом

```powershell
curl.exe -N http://localhost:8080/v1/chat/completions -H "Content-Type: application/json" --data-binary "@stream.json"
```

В терминале прокси появится `request: model=... stream=true (...)`, а после ответа — `tokens: prompt=... completion=...`.

Эндпоинты:

- `POST /v1/chat/completions` — основной хендлер (стриминг, склейка трейсов, tool-события);
- `GET /v1/models` — passthrough к апстриму (список моделей);
- `GET /health` — возвращает `ok`.

## Подключение агента (Codewhale)

Прокси зарегистрирован в Codewhale как кастомный провайдер `proxy` в `~/.codewhale/config.toml`:

```toml
[providers.proxy]
kind = "openai-compatible"
base_url = "http://localhost:8080/v1"
api_key = "proxy-local"
model = "deepseek-chat"
```

Ключ клиента прокси не проверяет — подойдёт любая непустая строка; реальный ключ DeepSeek живёт только в `API_KEY` в `.env`. Работают и интерактивный режим, и `codewhale exec --provider proxy`.

```powershell
$env:CODEWHALE_PROVIDER = "proxy"
codewhale
```

Разовая задача:

```powershell
codewhale exec --provider proxy --model deepseek-chat "ваша задача"
```

Без переменной окружения Codewhale идёт в DeepSeek напрямую — прокси остаётся опциональным режимом.

## Структура

```text
internal/proxy/      — обработчик, стриминг, отмена апстрима, склейка трейсов
internal/token/      — парсер SSE-потока и подсчёт токенов (CountSSE)
internal/config/     — чтение конфигурации из .env
internal/middleware/ — логирование запросов (statusRecorder с поддержкой Flush)
internal/server/     — HTTP-сервер и маршруты
internal/telemetry/  — инициализация OpenTelemetry (OTLP → Phoenix)
```


# Инструменты наблюдаемости для автоматизации с CodeWhale
Папка check_trace/ содержит скрипты для автоматической валидации OpenTelemetry‑трейсов, генерируемых прокси. Они нужны, чтобы в циклах с CodeWhale быстро проверять корректность структуры спанов и не тратить итерации на ручную диагностику.

## Зачем это нужно в связке с CodeWhale
Чёткий сигнал для агента. Скрипт check_trace.ps1 возвращает exit 0 при корректной иерархии спанов или exit 1 при ошибках (осиротевшие спаны, отсутствие данных и т. п.) — этого достаточно, чтобы CodeWhale понял, что нужно править код.
Автоматизированные итерации. Драйвер run_trace_loop.ps1 собирает прокси, отправляет тестовый запрос, запускает валидацию и передаёт отчёт агенту — весь цикл проверки укладывается в одну команду.
Изоляция проблем наблюдаемости. Отдельные скрипты позволяют отделить ошибки в логике прокси от проблем с экспортом телеметрии или настройками Phoenix: агент фокусируется только на исправлении структуры спанов.
## Что входит в набор
check_trace.ps1 — валидирует дерево спанов в Phoenix по trace_id (из параметра или из last_trace_id.txt).
last_trace_id.txt — временный файл с TraceID корневого спана после запроса (не коммитьте, файл в .gitignore).
run_trace_loop.ps1 — оркестратор цикла: сборка → запрос → валидация → отчёт для CodeWhale.
## Как использовать в цикле с агентом
Убедитесь, что Phoenix запущен, а прокси экспортирует телеметрию на localhost:4317.
Запустите цикл:
powershell
.\check_trace\run_trace_loop.ps1
CodeWhale получит отчёт о валидации и предложит правки в коде прокси — без ручного разбора трейсов.
Это служебные инструменты для этапа разработки и автоматизации отладки. В продакшн‑сборке они не требуются.