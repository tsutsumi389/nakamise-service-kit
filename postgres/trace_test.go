package postgres_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/tsutsumi389/nakamise-service-kit/internal/testenv"
	"github.com/tsutsumi389/nakamise-service-kit/postgres"
)

func TestQueriesAreTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := trace.NewTracerProvider(trace.WithSpanProcessor(rec))
	before := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(before) })

	pool := testenv.DB(t, nil)
	ctx := context.Background()
	const secret = "hanako@example.com"
	query := func(ctx context.Context) {
		if err := postgres.InTx(ctx, pool, func(tx pgx.Tx) error {
			var got string
			return tx.QueryRow(ctx, "-- name: FindMember :one\nSELECT $1::text", secret).Scan(&got)
		}); err != nil {
			t.Fatal(err)
		}
	}

	query(ctx)
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("追跡中でない処理の問い合わせが %d 件記録されました", n)
	}

	parent, span := tp.Tracer("test").Start(ctx, "親")
	query(parent)
	span.End()

	var names []string
	for _, s := range rec.Ended() {
		names = append(names, s.Name())
		if s.SpanContext().TraceID() != span.SpanContext().TraceID() {
			t.Errorf("%s が親の追跡につながっていません", s.Name())
		}
		if strings.Contains(fmt.Sprint(s.Attributes(), s.Events()), secret) {
			t.Errorf("%s に、問い合わせに渡した値が残っています", s.Name())
		}
	}
	for _, want := range []string{"pool.acquire", "BEGIN", "FindMember", "COMMIT"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s の記録がありません: %v", want, names)
		}
	}
}
