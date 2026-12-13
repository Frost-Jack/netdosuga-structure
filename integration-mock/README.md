# integration-mock

Local synthetic HTTP adapter fixture, with no SMTP or payment-provider connection. This folder is a standalone Go module and Docker build context.

Build/test: `go test ./...`, `docker build -t netdosuga-integration-mock .`.
Run with `APP_ENV=local MOCK_MODE=true`; other environments fail startup.
HTTP defaults to `:8083` (`HTTP_ADDR`). `MOCK_DELAY=250ms` and `MOCK_TIMEOUT=1500ms` accept positive durations up to 5s.

`POST /mock/payments` accepts scenario success/error/delay/timeout. Error returns 503. Delay and timeout sleep for their configured duration; a cancelled caller produces an error span.
Legacy `POST /mock/emails` accepts only synthetic mock/event_id/order_id fields with the fixed demo order ID. Legacy `GET /mock/deliveries` returns the last 100 legacy deliveries, oldest first, including the propagated trace ID. History is volatile and may include duplicates. No recipient addresses are accepted.

`/healthz` and `/readyz` report process readiness. Startup requires a writable business delivery journal. `/metrics` exports bounded HTTP labels and Go/process metrics. OTLP/gRPC defaults to `jaeger:4317` (`OTEL_EXPORTER_OTLP_ENDPOINT`), service name `integration-mock` (`OTEL_SERVICE_NAME`). W3C context propagates from HTTP headers. Logs are JSON stdout with operation trace/span IDs. SIGTERM allows 5s HTTP shutdown plus 3s telemetry flush. Docker runs UID 10001.

See `openapi.json` for the HTTP contract. The parent platform supplies the local Compose network and automated integration smoke.

The business demo adds `/mock/refunds` for pre-MVP fixtures and `/mock/business-emails` for synthetic events. No SMTP or refund provider is called. Each new business event is acknowledged after its journal record has been written and synced. A failed write returns 503. On restart the mock restores the event ID index from the journal, including entries older than the last 1000 displayed by `GET /mock/business-deliveries`. A torn final append is discarded. A malformed complete record blocks startup.

Both Compose stacks put the journal on the project’s `integration-mock-data` volume. Preserve that volume across restarts. For standalone use, set `BUSINESS_DELIVERY_STORE` to a file in a writable data directory. Keep a single writer per journal. The retained journal and index grow with the number of unique business events. This guarantee applies to the local mock only.

