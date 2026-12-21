# Evals (promptfoo)

Promptfoo-оценки прокси. Каждый конфиг — отдельная задача, каждый лежит своим
файлом `evals/<задача>.yaml`; его базлайн-выхлоп — рядом, `evals/<задача>.baseline.json`.

## Как запускать

```powershell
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

- `toolfix-glob.yaml` — голые glob-маски в `tool_call` чинятся на обратном пути
  (`*.go` → `./*.go`), валидные пути не искажаются. Хронология отладки:
  [docs/eval-toolfix-glob.md](../docs/eval-toolfix-glob.md).
- `tokens-overhead.yaml` — замер накладных токенов прокси: тот же запрос через
  proxy и direct (ds-chat и ds-v4), сравнение prompt/completion по token-сводке.
  Ассерты — только живость ответа, замер — в сводке, запускать с `--no-cache`.
  CLI-сводка promptfoo группирует токены по `id` модели и схлопывает proxy/direct
  в одну строку; разбивку по маршруту выдаёт `tokens-overhead-report.ps1` из
  JSON-выхлопа (`-o evals/tokens-overhead.json`).
