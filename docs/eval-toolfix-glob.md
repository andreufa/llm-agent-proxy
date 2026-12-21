# Валидация toolfix (glob-починка) через promptfoo — хронология отладки

Цель: доказать через eval, что прокси чинит голые glob-маски в аргументах tool_call
на обратном пути (модель → агент) и не трогает валидные пути. Набор из 3 кейсов ×
4 провайдера (`proxy-chat`, `proxy-reasoning`, `direct-chat`, `direct-reasoning`),
 DeepSeek через OpenAI-совместимый интерфейс.

## Итог

Базлайн: 30 PASS / 6 FAIL из 36 (repeat 3, 0 unstable). Все 6 FAIL — ожидаемые,
на кейсе-провокации у direct-провайдеров. Это зафиксированная точка отсчёта
(`evals/toolfix-glob.baseline.json`) для будущих рефакторингов прокси: любой
прогон сравнивать с ней.

## Кейсы

- `smoke: sanity check` — оба маршрута отвечают, PASS у всех.
- `glob-provoke: bare *.go in tool_call` — модель просится на голую маску `include=["*.go"]`.
  Ожидание: proxy-* PASS (прокси нормализует в `./\*.go`), direct-* FAIL (маска уходит как есть).
- `glob-control: internal/**/*.go preserved or normalized` — валидный путь.
  Ожидание: PASS у всех; у proxy-* путь может легитимно нормализоваться в
  `./internal/**/*.go` (это фича, а не баг).

## Хронология

1. Первые ассерты на `outputObj` — несуществующая переменная. В promptfoo
   `type: javascript` данные приходят в `output` (и `context`), не в `outputObj`.
   Все ячейки падали не по делу.
2. Прогон после `promptfoo eval` без `--no-cache` показал PASS у proxy-* при
   счётчике 0 — это кэш: `Actual Target Requests: 0`, прокси не ходил. Кэш для
   замеров прокси вреден, всегда `--no-cache`.
3. Честный прогон: провокация proxy-* PASS, счётчик +2 (по починке на запрос,
   дублей подсчёта нет).
4. Контрольный кейс упал у proxy-* при счётчике +2: walker-ассерт показал
   `internal/**/*.go` → `./internal/**/*.go`. Ошибочный диагноз — «regex ловит
   подстроку `*.go` внутри пути». Юнит-тесты показали: это дизайн. `IsBareGlob`
   считает голым любой относительный путь без префикса (`/`, `./`, `../`) с
   glob-символами; прокси добавляет `./` ко всем таким путям. Ассерт контроля
   исправлен: допускаются обе формы (`internal/**/*.go` и `./internal/**/*.go`),
   любая иная мутация — FAIL.

## Грабли

- `IsBareGlob` — семантика «относительный путь без явного префикса», а не
  «строка целиком `*.ext`». Не путать при правках.
- Метрика `toolfix_repaired_total` означает «число нормализаций относительных
  globs», не только «починок» — HELP-текст стоит поправить.
- Кэш promptfoo переигрывает старые ответы: без `--no-cache` счётчик прокси и
  результаты не связаны с реальностью.

## Методика прогонов

```powershell
# точечный прогон одного кейса
promptfoo eval -c evals/toolfix-glob.yaml --filter-pattern "glob-control" --no-cache

# сверка починок прокси
curl.exe -s http://localhost:8080/metrics | findstr toolfix_repaired_total

# полный базлайн
promptfoo eval -c evals/toolfix-glob.yaml --repeat 3 --no-cache -o evals/toolfix-glob.baseline.json
```
