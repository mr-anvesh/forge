// Package telemetry exports only server-generated identifiers and lifecycle
// timestamps. Never log runner output, credentials or workflow payloads.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func Start(ctx context.Context) (func(), error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func() {}, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, errors.New("cannot initialize OTLP trace exporter")
	}
	provider := sdk.NewTracerProvider(sdk.WithBatcher(exporter), sdk.WithResource(resource.NewSchemaless(attribute.String("service.name", "forge-server"))))
	otel.SetTracerProvider(provider)
	return func() {
		closing, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if provider.Shutdown(closing) != nil {
			slog.Warn("trace flush incomplete")
		}
	}, nil
}

// Reconstruct the span from committed timestamps so it survives a server
// restart. The read is best-effort and is always outside the ledger transaction.
func Resolved(ctx context.Context, db *pgxpool.Pool, id uuid.UUID) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var command, kind, path string
	var runner int64
	var reserved, resolved time.Time
	var offered, claimed, issued, delivered, started, finished *time.Time
	err := db.QueryRow(ctx, `SELECT p.command_id::text,coalesce(p.runner_id,0),t.kind,coalesce(l.startup_path,'unknown'),
 l.reserved_at,p.offered_at,p.claimed_at,p.launch_intent_at,p.delivery_at,t.started_at,t.completed_at,t.created_at
 FROM leases l JOIN pilot_runs p ON p.lease_id=l.id JOIN ledger_transactions t ON t.lease_id=l.id WHERE l.id=$1`, id).
		Scan(&command, &runner, &kind, &path, &reserved, &offered, &claimed, &issued, &delivered, &started, &finished, &resolved)
	if err != nil {
		return
	}
	_, span := otel.Tracer("forge").Start(ctx, "forge.lease", trace.WithTimestamp(reserved), trace.WithAttributes(
		attribute.String("lease.id", id.String()), attribute.String("command.id", command), attribute.Int64("runner.id", runner),
		attribute.String("startup.path", path), attribute.String("resolution", kind)))
	for _, event := range []struct {
		name string
		at   *time.Time
	}{
		{"offered", offered}, {"claimed", claimed}, {"launch.intent", issued}, {"launch.delivered", delivered}, {"job.started", started}, {"job.completed", finished},
	} {
		if event.at != nil {
			span.AddEvent(event.name, trace.WithTimestamp(*event.at))
		}
	}
	slog.Info("lease resolved", "lease_id", id, "command_id", command, "runner_id", runner, "resolution", kind, "trace_id", span.SpanContext().TraceID().String())
	span.End(trace.WithTimestamp(resolved))
}
