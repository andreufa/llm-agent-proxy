# Evals (promptfoo)

Promptfoo-оценки прокси. Каждый конфиг — отдельная задача, каждый лежит своим
файлом `evals/<задача>.yaml`; его базлайн-выхлоп — рядом, `evals/<задача>.baseline.json`.

## Как запускать

```powershell
# одна задача, явным -c
promptfoo eval -c evals/toolfix-glob.yaml --no-cache

# полный базлайн текущей задачи (repeat 3) в файл-точку-отсчёта
promptfoo eval -c evals/toolfix-glob.yaml --repeat 3 --no-cache -o evals/toolfix-glob.baseline.json

# несколько задач сразу (promptfoo скомбинирует их в один прогон, провайдеры дедуплицируются)
promptfoo eval -c evals/toolfix-glob.yaml -c evals/other-task.yaml --no-cache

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
