package event

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	eventv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/event/v1"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tsutsumi389/nakamise-service-kit/postgres"
)

// Outbox は送信予定のイベントを書く。
type Outbox struct{ source string }

// NewOutbox は、source というサービス名でイベントを出す Outbox を作る。
func NewOutbox(source string) *Outbox { return &Outbox{source: source} }

// Add はイベントを送信予定に加える。業務データの変更と同じ tx を渡す。
func (o *Outbox) Add(ctx context.Context, tx pgx.Tx, shopID string, occurredAt time.Time, payload proto.Message) error {
	body, err := anypb.New(payload)
	if err != nil {
		return fmt.Errorf("event: 変換: %w", err)
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	id := uuid.NewV7().String()
	data, err := proto.Marshal(&eventv1.Envelope{
		Id:          id,
		Source:      o.source,
		OccurredAt:  timestamppb.New(occurredAt),
		ShopId:      shopID,
		Payload:     body,
		Traceparent: carrier["traceparent"],
	})
	if err != nil {
		return fmt.Errorf("event: 変換: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO kit.outbox (event_id, subject, data) VALUES ($1, $2, $3)`,
		id, subjectOf(payload), data); err != nil {
		return fmt.Errorf("event: 送信予定の保存: %w", err)
	}
	return nil
}

const (
	relayBatch      = 100
	relayInterval   = 200 * time.Millisecond
	relayLockKey    = 0x6e616b61 // 同じDBで Relay を1台だけ動かすためのロック番号
	outboxRetention = 7 * 24 * time.Hour
	cleanupInterval = time.Hour
)

// Relay は送信予定のイベントを、書かれた順に NATS へ送る。
type Relay struct {
	pool *pgxpool.Pool
	js   jetstream.JetStream
	log  *slog.Logger
}

func NewRelay(pool *pgxpool.Pool, js jetstream.JetStream, log *slog.Logger) *Relay {
	return &Relay{pool: pool, js: js, log: log}
}

// Run は ctx が終わるまで送り続ける。送信に失敗したイベントは残り、次の回で送り直す。
func (r *Relay) Run(ctx context.Context) error {
	var lastCleanup time.Time
	for {
		n, err := r.flush(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.log.ErrorContext(ctx, "イベントを送れませんでした。後で送り直します", "error", err)
		}
		if time.Since(lastCleanup) > cleanupInterval {
			lastCleanup = time.Now()
			if err := r.cleanup(ctx); err != nil && ctx.Err() == nil {
				r.log.WarnContext(ctx, "送信済みイベントを片付けられませんでした", "error", err)
			}
		}
		if err == nil && n == relayBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(relayInterval):
		}
	}
}

func (r *Relay) flush(ctx context.Context) (int, error) {
	var sent []int64
	var sendErr error
	err := postgres.InTx(ctx, r.pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, relayLockKey).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil
		}
		rows, err := tx.Query(ctx,
			`SELECT seq, event_id::text, subject, data FROM kit.outbox
			 WHERE published_at IS NULL ORDER BY seq LIMIT $1`, relayBatch)
		if err != nil {
			return err
		}
		type row struct {
			Seq     int64
			EventID string
			Subject string
			Data    []byte
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		for _, e := range batch {
			// 1件でも失敗したら止め、後のイベントが先に届かないようにする。
			if _, sendErr = r.js.Publish(ctx, e.Subject, e.Data, jetstream.WithMsgID(e.EventID)); sendErr != nil {
				break
			}
			sent = append(sent, e.Seq)
		}
		_, err = tx.Exec(ctx, `UPDATE kit.outbox SET published_at = now() WHERE seq = ANY($1)`, sent)
		return err
	})
	return len(sent), errors.Join(err, sendErr)
}

func (r *Relay) cleanup(ctx context.Context) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM kit.outbox WHERE published_at < $1`, time.Now().Add(-outboxRetention))
	return err
}
