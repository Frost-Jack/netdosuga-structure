# Приёмочные тесты Netdosuga

Команды выполняются из корня репозитория. Нужны Python 3.11+, Docker Compose с Linux-контейнерами и Git. Браузерные проверки используют Playwright. Для HA-проверок нужен PowerShell.

## Команды

| Набор | Команда |
|---|---|
| Go и PostgreSQL | `python platform/tests/coverage_run.py` |
| Быстрая проверка работоспособности | `python platform/tests/acceptance_run.py sanity` |
| Функциональные и негативные сценарии, проверка телеметрии | `python platform/tests/acceptance_run.py functional` |
| Браузер | `python platform/tests/acceptance_run.py browser` |
| Восстановление и Kafka | `python platform/tests/acceptance_run.py faults` |
| L-01, каталог | `python platform/tests/acceptance_run.py load-catalog` |
| L-02, оформление и оплата | `python platform/tests/acceptance_run.py load-orders` |

`--case F-09 --case N-10a` запускает указанные сценарии и их варианты. Для двух независимых функциональных прогонов выполните одну и ту же команду дважды на одной версии файлов. Нагрузочные профили запускать отдельно при свободном стенде.

Каждый запуск создаёт новый Compose-проект, собственную сеть и тома. Порты приложений назначаются динамически на loopback. Тесты используют уникальные данные и сохраняют отчёты в `platform/test-results/<run_id>/`. HA-скрипт получает копию конфига маршрутизации из каталога прогона. Приёмочный запуск принудительно выбирает `mock`, использует `bootstrap.env` и убирает переменные `SBER_*` из окружения дочерних процессов. Прогоны отказов и нагрузки выполняйте по одному. Инструкция для [отдельной проверки у Сбера](../SBER.md) требует доступа к тестовому магазину.

## Браузеры и покрытие

```powershell
python -m pip install playwright
python -m playwright install chromium
python platform/tests/acceptance_run.py browser --browser chrome
python platform/tests/acceptance_run.py browser --browser edge
$env:YANDEX_BROWSER_PATH = 'C:\path\to\browser.exe'
python platform/tests/acceptance_run.py browser --browser yandex
```

Проверки по умолчанию используют Chromium из Playwright. Для Chrome, Edge и Яндекс Браузера нужны их установленные версии. Имя и версия браузера сохраняются в `browser-version.txt`. Для L-01 можно передать тот же `--browser`.

Сбор покрытия по операторам собственного `gateway/web/app.js`:

```powershell
npm --prefix platform/test-results/javascript install --no-audit --no-fund istanbul-lib-instrument@6.0.3 istanbul-lib-coverage@3.2.2
python platform/tests/acceptance_run.py browser --js-coverage
```

Профиль покрытия Go формируется для каждого модуля. Общий процент рассчитывается по суммарному числу операторов. При отсутствии обязательного теста с базой данных, статусе `SKIP` или покрытии ниже 85% команда возвращает ошибку. Проверки используют три отдельные базы. Для прогона с локальным комплектом Go предусмотрен флаг `--local-go`. Каталог с исполняемым файлом `go` также должен быть в `PATH`.

Для объединения Go-тестов с покрытием сервисов от запросов к инструментированному стенду:

```powershell
python platform/tests/acceptance_run.py functional --go-coverage
python platform/tests/acceptance_run.py browser --go-coverage --js-coverage
python platform/tests/coverage_run.py --app-run platform/test-results/<functional_run_id> --app-run platform/test-results/<browser_run_id>
```

Профили должны соответствовать одной версии исходников. `--app-run` принимает только отчёты со статусом PASS, без `error` и `cleanup_error`, со всеми дочерними проверками PASS; остальные отклоняются до запуска Docker. Реплики пишут счётчики при штатной остановке, два тестовых источника объединяются по блокам исходного кода. Сгенерированные Go-файлы исключаются по метке генератора. Покрытие JavaScript считается отдельно.

## Отчёты

`acceptance.json` и `go-coverage.json` содержат статусы, время сценариев, `run_id` и контрольную сумму исходников. Отчёт нагрузки включает задержки, ошибки, распределение по репликам, ресурсы и outbox. Отчёт HA сохраняет время восстановления чтения, записи и репликации.

```powershell
python platform/tests/acceptance_matrix.py --output platform/test-results/matrix.json
$runs = @('<sanity>', '<functional_1>', '<functional_2>', '<browser>', '<chrome>', '<edge>', '<yandex>', '<faults>', '<load_catalog>', '<load_orders>')
$reports = $runs | ForEach-Object { "platform/test-results/$_/acceptance.json" }
python platform/tests/acceptance_matrix.py @reports platform/test-results/<go_run_id>/go-coverage.json --gate --output platform/test-results/matrix.json
```

В первой команде формируется пустая матрица. Для окончательной проверки замените имена в угловых скобках идентификаторами запусков одной версии файлов. Подставляйте оба функциональных отчёта. Любое изменение учитываемых Git файлов, включая новые файлы вне списка исключений Git, меняет контрольную сумму. Сохраняйте доказательства внутри `platform/test-results/`.

В матрице перечислены проверки и исходы, участки кода, приоритеты и все идентификаторы FR/NFR. Без результата исход отмечен BLOCKED. Один PASS теста верхнего уровня не доказывает выполнение вложенных проверок. Пропущенный подслучай остаётся SKIP. PASS из незавершённого или аварийного отчёта не используется как подтверждение.

Флаг `--gate` требует от 85% пройденных исходов и успешного результата каждого P0 и P1. В `evidence_checks` дополнительно проверяются два полных функциональных отчёта с разными `run_id`, полные прогоны Chrome, Edge и Яндекс Браузера с версиями, покрытие собственного JS, каждого из шести модулей Go и взвешенного итога Go. Для кода везде действует порог 85%. Для регрессии повторного оформления проверяйте `F-10-changed-cart`. Повтор прежнего ключа возвращает исходный заказ и сохраняет изменённую корзину.

В `observations.O-01` функционального отчёта остаются безопасная структура трассы, имена сервисов и операций, связи, длительности и сведения о проверенных парах вызовов. Реальный тест магазина учитывается отдельно от локального допуска в `external_bank`. Результат локальных имитаций банковского HTTP не является доказательством работы конкретного мерчанта.

Источники для нумерации требований и последовательности операций приведены в «Тех платформы ЛР 1.pdf», стр. 1–3, и `netdosuga_architecture.pdf`, стр. 3–11. Указанный ранее `netdosuga-lab3.pdf` отсутствует в локальных материалах. Фактические границы стенда проверяются по конфигурациям Compose, контрактам и результатам запусков.

Штатные smoke/business/MVP-команды из `compose.tests.yaml` доступны отдельно для уже работающего стенда. Для проверки всех панелей Grafana выполните полный набор. До первой оплаты smoke проверяет запрос панели 16 и счётчики гистограммы. После контрольной покупки business дожидается положительного конечного p95 задержки подтверждения.
