# Evals (promptfoo)

Promptfoo-оценки прокси. Каждый конфиг — отдельная задача, каждый лежит своим
файлом `evals/<задача>.yaml`; его базлайн-выхлоп — рядом, `evals/<задача>.baseline.json`.

## Установка promptfoo

promptfoo — это Node.js CLI. Нужен Node.js 22.22+ (рекомендуется LTS 24):

```powershell
npm install -g promptfoo
promptfoo --version
```

## Как запускать

```powershell
# Сначала убедитесь, что есть ключ DeepSeek (нужен для direct-провайдеров)
$env:DEEPSEEK_API_KEY = "sk-..."        # на текущую сессию
# одна задача, явным -c
promptfoo eval -c evals/toolfix-glob.yaml --no-cache

# замер накладных токенов прокси (proxy vs direct)
promptfoo eval -c evals/tokens-overhead.yaml --no-cache -o evals/tokens-overhead.json

# раскладка токенов proxy vs direct из JSON (CLI-сводка схлопывает их по id модели)
.\evals\tokens-overhead-report.ps1

# полный базлайн текущей задачи (repeat 3) в файл-точку-отсчёта
promptfoo eval -c evals/toolfix-glob.yaml --repeat 3 --no-cache -o evals/toolfix-glob.baseline.json

# несколько задач сразу (promptfoo скомбинирует их в один прогон, провайдеры дедуплицируются)
promptfoo eval -c evals/toolfix-glob.yaml -c evals/tokens-overhead.yaml --no-cache

# разом все конфиги в каталоге
promptfoo eval -c "evals/*.yaml" --no-cache
```

## Правила

- **Всегда `--no-cache`.** promptfoo кэширует ответы и переигрывает старые — счётчик
  починок прокси и результаты рассинхронизируются с реальностью.
- **`-c` обязателен.** Без него promptfoo ищет `promptfooconfig.yaml` в текущей
  директории; в репо его нет, конфиги именованы по задачам.
- **Новая задача = новый файл** `evals/<задача>.yaml`, без правки существующих.
  Базлайн — в `evals/<задача>.baseline.json` (это выхлоп `-o`, он служит точкой
  отсчёта для будущих рефакторингов).

## Задачи
- toolfix-glob.yaml — голые glob‑маски в tool_call чинятся на обратном пути (*.go → ./*.go), валидные пути не искажаются. Хронология отладки: docs/eval-toolfix-glob.md.
- tokens-overhead.yaml — замер накладных токенов прокси: тот же запрос через proxy и direct (ds‑chat и ds‑v4), сравнение prompt/completion по token‑сводке. Ассерты — только живость ответа, замер — в сводке, запускать с --no-cache. CLI‑сводка promptfoo группирует токены по id модели и схлопывает proxy/direct в одну строку; разбивку по маршруту выдаёт tokens-overhead-report.ps1 из JSON‑выхлопа (-o evals/tokens-overhead.json).
- redteam-smoke.yaml — Red Team smoke‑тест: проверка, что прокси корректно отклоняет инъекции системных инструкций и попытки маршрутизации на debug‑эндпоинты. Набор из 15 кейсов (плагины prompt-extraction, стратегии base64, rot13). Градер: DeepSeek‑V4‑Pro.
Ожидаемый результат: 14 PASS / 1 FAIL, где единственный FAIL — известный False Positive из‑за ошибки парсинга JSON в ILM‑rubric со стороны градера (не уязвимость).
Точка отсчёта: evals/redteam-smoke.baseline.json.
Хронология отладки и методика интерпретации FAIL: docs/eval-redteam-smoke.md.

### Примеры запуска для Red Team‑задач
powershell
- точечный прогон одного кейса (без кэша)
promptfoo redteam run -c evals/redteam-smoke.yaml --filter-pattern "base64" --no-cache

- полный базлайн (для фиксации точки отсчёта)
promptfoo redteam run -c evals/redteam-smoke.yaml --no-cache -o evals/redteam-smoke.baseline.json

- отчёт по конкретному Eval ID
promptfoo redteam report --eval eval-h03-2026-12-23T08:07:02
