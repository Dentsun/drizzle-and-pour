package api

import (
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// traced joins the caller's trace: it extracts the incoming traceparent and runs next inside a server span named
// after the matched route. The tracer is read per request so it follows otel.Setup, which runs after Routes is built.
func traced(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("network-sim/api").Start(ctx, r.Method, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		r = r.WithContext(ctx)
		next.ServeHTTP(w, r)
		// The mux fills Pattern on this request while routing, so the name is the route, not a path with a date in it.
		if r.Pattern != "" {
			span.SetName(r.Pattern)
		}
	})
}
