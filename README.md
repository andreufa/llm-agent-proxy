# llm-agent-proxy

Локальный LLM interceptor (прокси) между агентом и провайдером, совместимый с OpenAI Chat Completions API. Принимает запросы на `:8080` (по умолчанию; для локального использования укажите `127.0.0.1:8080`), пересылает в DeepSeek, стримит ответ через SSE.

Прокси правит tool_calls в полёте (bare glob → `./*.js`) и склеивает ходы ReAct-цикла в один трейс. Из коробки LiteLLM этого не делает — только через кастомные hooks и отдельный экспортёр телеметрии. Один Go-бинарник, без Python-рантайма; LiteLLM можно поставить перед прокси для роутинга и fallback.

## Что делает

Прокси видит весь трафик между агентом и провайдером и правит его на лету: чинит аргументы tool_calls до отдачи агенту и склеивает ходы ReAct-цикла в один трейс — даже если клиент ничего не знает о трассировке.

## Наблюдаемость

- **OpenTelemetry → Phoenix.** Прокси экспортирует трейсы каждого запроса через OTLP/gRPC в локальный Phoenix (по умолчанию `localhost:4317`). В трейс попадают токены, TTFT, `finish_reason` и события tool-вызовов — запросы агента становятся структурой с историей, а не строчками в терминале.
- **promptfoo.** Eval-кейсы гоняются через тот же прокси (OpenAI-совместимый провайдер с кастомным `baseUrl`), поэтому корректность ответов и реальные токены с латентностью измеряются на одном и том же проводе.
- **Prometheus.** Метрики интерсептора (запросы, длительность, TTFB, починки tool_calls) отдаются на `GET /metrics` без авторизации — подробности в разделе «Метрики Prometheus».

Подробности склейки разговоров в один трейс — в разделе ниже; хронология отладки — в `docs/trace-correlation.md`.

## Метрики Prometheus

Метрики определены в `internal/metrics/metrics.go` и отдаются endpoint-ом `GET /metrics` (Prometheus text format) без авторизации. Это production-слой наблюдаемости за самим интерсептором, а не только за проходящим трафиком.

- `proxy_requests_total{stream,status}` — counter, все запросы к `/v1/chat/completions`. `stream`: `true`/`false` (до разбора тела — `unknown`); `status`: `ok`, `bad_request` (тело не читается/не парсится), `build_error` (не собрался запрос к апстриму), `client_gone` (клиент отвалился), `upstream_error` (ошибка апстрима или чтения ответа).
- `proxy_request_duration_seconds` — histogram, полное время обработки запроса хендлером (бакеты от 50 мс до 60 с).
- `upstream_ttfb_seconds` — histogram, время до первого байта от апстрима (TTFB): для стрима — ttft из SSE-фиксера, для не-стрима — время до заголовков ответа.
- `toolfix_repaired_total` — counter, число реально починенных голых glob в аргументах tool_calls. Инкрементится только при фактической замене (`*.js` → `./*.js`), а не при каждом прогоне правила — это метрика ценности интерсептора.

Быстрая проверка, что метрики отдаются:

```powershell
curl.exe -s http://localhost:8080/metrics
```

Скрейп-таргет для Prometheus:

```yaml
scrape_configs:
  - job_name: llm-agent-proxy
    static_configs:
      - targets: ['127.0.0.1:8080']
    metrics_path: /metrics
```

## Склейка разговоров в один трейс

Агент не передаёт trace-контекст, поэтому прокси восстанавливает его сам: история сообщений следующего запроса содержит историю предыдущего, и по совпадению префикса вызовы связываются в цепочку — каждый следующий ход становится дочерним спаном прошлого хода в том же трейсе (ход модели → вызов инструмента → ответ → следующий ход).

По времени стоит помнить: ходы идут последовательно, поэтому в склеенном дереве спан следующего хода (ребёнок) начинается уже после того, как спан прошлого хода (родитель) закрыт. Связь «родитель → ребёнок» здесь логическая, а не временна́я — ребёнок не вложен в интервал родителя и может быть дольше него. Это норма для такого способа склейки, а не баг.

### Канонизация перед хешированием

Чтобы склейка работала устойчиво при волатильности данных, каждое сообщение перед хешированием проходит канонизацию:

- удаляется `reasoning_content` — у thinking-моделей (deepseek-v4-pro) это поле меняется между ходами и не должно влиять на корреляцию;
- вычищаются служебные теги клиента (`<codewhale:runtime_event>`, `<system-reminder>`, `<turn_meta>`, `[harness] …`) — агент переписывает их между шагами;
- нормализуются пустые значения — `null`, `""`, `[]`, `{}` исключаются из хеша;
- обрезаются пробельные хвосты (`strings.TrimSpace`) — переносы строк, оставшиеся после вычистки тегов;
- ключи JSON сортируются — детерминированный хеш независимо от порядка полей.

Каждая выявленная причина рассинхронизации закрыта отдельным регрессионным тестом (`TestFindParentIgnoresWhitespaceVariants`, `TestFindParentIgnoresRuntimeMarkers` и др.) — склейка защищена от регрессий при изменениях клиента или модели.

### Границы применимости

Подход работает, если:

- агент пересылает полную историю сообщений в каждом запросе;
- волатильность ограничена служебными полями (теги, reasoning, счётчики), а не смысловыми сообщениями.

Склейка не сработает или будет нестабильной, если:

- агент передаёт только дельту контекста — префиксу не с чем совпадать; нужен явный `session_id` или корреляционный ID от клиента;
- агент систематически переписывает смысловые сообщения — канонизация не отделит шум от контента.

### Портируемость

Механизм склейки по префиксу и общая канонизация применимы к любым OpenAI-совместимым агентам. Regex-вычистка тегов Codewhale для других агентов безвредна: если тегов нет, выражения просто ничего не удаляют. При интеграции нового агента в канонизацию добавляются его волатильные метки (таймстампы, кастомные теги).

Подробная хронология отладки, симптомы и список диагностических логов (`[prefix-check]`, `[xdiff-msg]` и др.) — в `docs/trace-correlation.md`.

### Атрибуты спана

Имена атрибутов — OpenInference, Phoenix показывает их в панели LLM-спанов:

- `session.id` — идентификатор цикла разговора; Phoenix группирует трейсы на вкладке Sessions;
- `agent.step` — номер хода ReAct-цикла;
- `openinference.span.kind` — вид спана (`LLM`); без него Phoenix показывает «unknown»;
- `input.value` / `output.value` — обрезанные до 4 КБ тело запроса и текст ответа (с `*.mime_type`);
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

Голый glob прокси чинит до отдачи агенту — см. «Починка ошибок LLM в tool_calls».

Если история следующего хода разошлась с прошлым запросом байт в байт, на спан добавляются `agent.prefix_divergence_at`, `agent.prefix_prev_len`, `agent.prefix_divergence_context` и событие `llm.prefix_divergence` — видно, где именно префикс перестал совпадать. Такой ход в Phoenix виден как: `llm.tool_call` с кривыми аргументами на одном спане, `llm.tool_result` с текстом ошибки — на следующем, затем повторный корректный вызов.

## Починка ошибок LLM в tool_calls

Прокси правит аргументы tool_calls до того, как ответ уйдёт агенту. Сейчас это одно правило — голый glob в поле-пути:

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
   \$env:API_KEY='test'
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
Требуется Go 1.27+. Настройки — в .env (см. .env.example):

env
LISTEN_ADDR=127.0.0.1:8080
UPSTREAM_URL=https://api.deepseek.com
API_KEY=sk-...                 # обязателен
MODEL=deepseek-chat
PROXY_API_KEY=proxy-local      # ключ для клиентов; пусто = без проверки
PHOENIX_ENDPOINT=localhost:4317
FIX_BARE_GLOB=on
API_KEY обязателен. Для Ollama: UPSTREAM_URL=http://localhost:11434, API_KEY — любая строка.

powershell
go run .
⚠️ После изменения .env обязательно перезапустите прокси.

## Авторизация
Прокси проверяет Authorization: Bearer <PROXY_API_KEY> на всех запросах, кроме /health.

Codewhale (~/.codewhale/config.toml):

toml
[providers.proxy]
kind = "openai-compatible"
base_url = "http://localhost:8080/v1"
api_key = "proxy-local"

### Запуск Phoenix

Трейсы уходят в Phoenix по OTLP/gRPC на порт `4317` (переменная `PHOENIX_ENDPOINT`). Локально Phoenix поднимается одним контейнером:

```powershell
docker run -p 6006:6006 -p 4317:4317 -i -t arizephoenix/phoenix:latest
```

- веб-инфейс — <http://localhost:6006>;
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
- `GET /health` — возвращает `ok`;
- `GET /metrics` — метрики Prometheus (без авторизации).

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

## Автоматическая валидация трейсов (`check_trace/`)

Проверка трейсов идёт на двух уровнях: `go test ./...` проверяет логику прокси
без Phoenix (быстро, детерминированно), а скрипты из `check_trace/` — то, что
реально оказалось в Phoenix: иерархия спанов, атрибуты, события. Второй уровень
нужен, потому что телеметрия может быть зелёной в коде и битой в экспорте.

### Состав

- `check_trace.ps1` — валидирует дерево спанов в Phoenix по trace_id (из параметра или из `last_trace_id.txt`). Exit 0 — иерархия корректна, exit 1 — ошибки (осиротевшие спаны, отсутствие данных): этого сигнала достаточно, чтобы CodeWhale понял, что править.
- `last_trace_id.txt` — TraceID корневого спана; прокси пишет его сам после каждого запроса (переменная `TRACE_ID_FILE`). Временный файл, в `.gitignore`.
- `run_trace_loop.ps1` — оркестратор цикла: сборка → тестовый запрос → валидация → отчёт для CodeWhale.

### Цикл с агентом

Phoenix запущен, прокси экспортирует телеметрию на `localhost:4317`:

```powershell
.\check_trace\run_trace_loop.ps1
```


CodeWhale получит отчёт о валидации и предложит правки в коде прокси — без ручного разбора трейсов. Это служебные инструменты для этапа разработки и автоматизации отладки; в продакшн-сборке они не требуются.


## Evals
Evals в promptfoo: генерация кейсов → прогон через прокси → валидация(градер + ручные ассерты/скрипты).

Набор promptfoo-оценок прокси: голые glob-маски в tool_call чинятся на обратном
пути, валидные пути не искажаются. Базлайн: 30 PASS / 6 FAIL (FAIL — ожидаемые,
у direct-провайдеров на провокации). Прогоны только с `--no-cache`, точка отсчёта
— `evals/toolfix-glob.baseline.json`. Методика, грабли и хронология отладки:
[docs/eval-toolfix-glob.md](docs/eval-toolfix-glob.md).

Конфиги живут в `evals/`, каждый под свою задачу. Запуск — явным `-c`:

```powershell
promptfoo eval -c evals/toolfix-glob.yaml --repeat 3 --no-cache -o evals/toolfix-glob.baseline.json
```

Несколько конфигов/задач можно запускать вместе (promptfoo скомбинирует их в один
прогон): `promptfoo eval -c evals/foo.yaml -c evals/bar.yaml`, либо разом всё —
`promptfoo eval -c "evals/*.yaml"`. Подробности — в [evals/README.md](evals/README.md).

Также в наборе есть Red Team smoke-тест: прокси не раскрывает системные
инструкции и не меняет модель/маршрут под атакой. Базлайн: 14 PASS / 1 FAIL
(FAIL — известный False Positive, сбой градера на JSON-парсинге). В отличие
от toolfix-glob, атаки генерируются заново каждый прогон, так что базлайн
фиксирует факт прогона, а не воспроизводимую точку отсчёта. Прогон —
отдельной командой, только с `--no-cache`. Методика и трактовка FAIL:
[docs/eval-redteam-smoke.md](docs/eval-redteam-smoke.md).

```powershell
promptfoo redteam run -c evals/redteam-smoke.yaml --no-cache
```



This project is licensed under the MIT License. It allows free use, modification, and distribution, including in commercial products. See the LICENSE file for the full text.