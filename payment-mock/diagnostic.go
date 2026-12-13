package main

import (
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Direct mock callers may put credentials or links in arbitrary identifiers.
// Structural diagnostics contain only application-owned operations and numbers.
func paymentDiagnostic(span trace.Span, operation string, status int, amount int64) (map[string]any, map[string]any) {
	request := map[string]any{"operation": operation, "amount_cents": amount}
	response := map[string]any{"operation": operation, "status": status, "amount_cents": amount}
	in, _ := json.Marshal(request)
	out, _ := json.Marshal(response)
	span.SetAttributes(attribute.String("app.request", string(in)), attribute.String("app.response", string(out)))
	return request, response
}
