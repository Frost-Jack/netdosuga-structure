# Identity Service

Самостоятельный Go-модуль для регистрации, аутентификации и серверных сессий. Сервис работает внутри сети Compose и предоставляет gRPC на порту 50054, совместимый внутренний HTTP API и диагностические endpoints на порту 8084. Внешний HTTP API обслуживает Gateway.

## Архитектура

- `service.go` — доменные модели, проверка входных данных, сценарии регистрации, входа, проверки сессии и выхода. Интерфейсы хранилища и криптографии позволяют проверять бизнес-логику с подменяемыми зависимостями.
- `postgres.go` — параметризованные запросы, версионная транзакционная миграция, демонстрационные аккаунты и фоновая очистка. Регистрация пользователя и создание первой сессии выполняются атомарно.
- `security.go` — bcrypt для паролей, UUID для идентификаторов новых пользователей, криптографически случайные 32-байтовые токены сессий и SHA-256 для их хешей.
- `http.go`, `grpc.go`, `api/identity.proto` — два транспорта с общей бизнес-логикой. HTTP сохраняет существующие контракты Gateway и Order Service, gRPC доступен новым внутренним клиентам.
- `config.go`, `main.go`, `internal/observe/` — настройки, запуск, завершение по сигналу, метрики, логи и трассировка.

## API

Роли передаются строками `customer` (Buyer), `vendor` и `admin`. Публичная регистрация принимает только первые две роли. Существующее поле `name` обязательно.

| RPC IdentityService | Внутренний HTTP | Внешний API Gateway |
|---|---|---|
| Register | POST /v1/register | POST /api/v1/auth/register |
| Login | POST /v1/login | POST /api/v1/auth/login |
| Logout | POST /v1/logout | POST /api/v1/auth/logout |
| ValidateSession | GET /v1/session | GET /api/v1/auth/session |
| GetCurrentUser | GET /v1/session | GET /api/v1/auth/me |

RPC-пакет `netdosuga.identity.v1` описан в [identity.proto](api/identity.proto). Регистрация и вход возвращают публичный объект пользователя (id, email, name, role, created_at), непрозрачный токен и expires_at. Проверка сессии и получение текущего пользователя возвращают те же публичные данные и срок действия. В gRPC токен передаётся в SessionRequest, в HTTP — в заголовке Authorization Bearer. Logout идемпотентен, в HTTP возвращает 204. Все даты — RFC3339.

Ошибки: InvalidArgument (400), Unauthenticated (401), AlreadyExists (409), ResourceExhausted (429), Internal (500), Unavailable (503). Gateway и бизнес-сервисы могут вернуть Forbidden (403) при недостаточной роли или нарушении правил владения. Детали PostgreSQL, пароли и токены исключены из клиентских ошибок, логов и атрибутов трасс.

Gateway устанавливает HttpOnly, SameSite=Lax cookie `nd_session` со сроком сессии и Secure при HTTPS или COOKIE_SECURE=true. Для защищённых бизнес-операций Gateway получает актуальную личность и проверяет допустимую роль, затем передаёт исходный bearer в Order Service. Order Service повторно проверяет сессию и владельца заказов, событий и билетов. Cross-site мутации отклоняются действующей защитой Origin/Fetch-Site.

## PostgreSQL

Схема `identity`:

| Таблица | Поля |
|---|---|
| users | id (text, PK), email (unique, плюс уникальный индекс lower(email)), name, role (CHECK), password_hash, created_at, updated_at |
| sessions | token_hash (PK), user_id (FK), expires_at, id (unique UUID), created_at, revoked_at |
| login_attempts | account_hash (PK, SHA-256 нормализованного email), attempts, expires_at |
| schema_migrations | version (PK) |

Порядок старых столбцов, идентификаторы, хеши, роли и действующие сессии сохраняются. У старых записей, у которых ранее отсутствовали даты создания и изменения, эти поля заполняются временем миграции. Существующие токены продолжают проверяться. Миграция сериализуется advisory lock и выполняется в транзакции. Индексы по expires_at, user_id и revoked_at поддерживают работу с сессиями.

Вход ограничен двадцатью попытками на нормализованный email за минуту во всех репликах Identity Service. Успешный вход сбрасывает лимит. Регистрация дополнительно ограничена по peer IP (20 запросов за минуту на экземпляр сервиса); для HTTP через Gateway это адрес доверенного Gateway, произвольные клиентские forwarded-заголовки игнорируются. Лимит активных ключей регистрации — 10000. Неверный пароль и неизвестный email возвращают одинаковый ответ, обе ветки выполняют проверку bcrypt.

При выходе фиксируется revoked_at. Просроченные сессии и отозванные более суток назад удаляются фоновым процессом вместе с устаревшими счётчиками попыток. Проверка истечения и отзыва выполняется в БД для каждого запроса независимо от очистки.

## Конфигурация

| Переменная | Значение по умолчанию |
|---|---|
| DATABASE_URL | обязательная |
| HTTP_ADDR | :8084 |
| GRPC_ADDR | :50054 |
| SESSION_TTL | 24h |
| SESSION_CLEANUP_INTERVAL | 1h |
| DATABASE_CONNECT_TIMEOUT | 5s |
| DATABASE_STARTUP_TIMEOUT | 20s |
| DATABASE_MAX_CONNS | 10 |
| DATABASE_MIN_CONNS | 0 |
| LOG_LEVEL | info |
| OTEL_EXPORTER_OTLP_ENDPOINT | jaeger:4317 |
| OTEL_SERVICE_NAME | identity-service |
| APP_ENV | local |
| MVP_SEED_PASSWORD | demo12345 (только явно заданное APP_ENV=local) |

Для локальной совместимости оставлен минимум 8 байт пароля (максимум 72 байта bcrypt). В APP_ENV=test и APP_ENV=production новые аккаунты требуют минимум 15 символов, ранее созданные пользователи могут входить с существующими паролями. Пять демонстрационных аккаунтов создаются только при явном APP_ENV=local; при повторном запуске их пароли и идентификаторы сохраняются.

В production обязательны TLS_CERT_FILE и TLS_KEY_FILE (TLS 1.2+ для обоих транспортов) и проверка имени PostgreSQL через TLS (sslmode=verify-full). OTLP в production использует TLS. Текущие Gateway и Compose предназначены для локального MVP, полное внешнее TLS-развёртывание платформы потребует настройки окружения и инфраструктуры.

## Запуск и проверка

Из корня репозитория:

```powershell
docker compose -f platform/compose.yaml up -d --build --wait
docker compose -f platform/compose.ha.yaml up -d --build --wait
```

Выберите один вариант. Оба используют постоянные тома PostgreSQL. gRPC и Identity HTTP не публикуются наружу. /healthz, /readyz и /metrics доступны внутри сети; readiness требует PostgreSQL в режиме read-write. Prometheus собирает HTTP/gRPC запросы, коды результатов и длительность; OpenTelemetry сохраняет контекст и трассирует операции PostgreSQL и сессий без их секретных значений.

Из каталога identity-service (Go 1.25.3):

```powershell
go test ./...
go vet ./...
go test -race ./...
$env:TEST_DATABASE_URL='postgres://user:password@localhost:5432/testdb?sslmode=disable'
go test -count=1 ./...
```

Для интеграционных тестов нужна отдельная тестовая БД PostgreSQL с правом создавать схемы. Тесты создают и удаляют собственную случайную схему, проверяют миграцию старой базы, сохранение сессии, гонку регистрации, лимиты входа, ревокацию, HTTP и фактическую сериализацию gRPC.

Protobuf генерируется теми же версиями, что и в Order Service:

```powershell
docker build -t netdosuga-identity-proto:local -f order-service/tools/Dockerfile.proto order-service
docker run --rm -v "${PWD}/identity-service:/src" --entrypoint protoc netdosuga-identity-proto:local --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative api/identity.proto
```

Развёртывание платформы и штатные интеграционные сценарии: [платформа](../platform/README.md), [автотесты](../platform/tests/README.md). Рекомендации по безопасности: [OWASP Authentication](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html), [Password Storage](https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html), [Session Management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html).
