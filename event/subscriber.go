package event

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	eventv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/event/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	"github.com/tsutsumi389/nakamise-service-kit/postgres"
)

// Meta はイベントの共通情報。
type Meta struct {
	ID         string
	Source     string
	ShopID     string
	OccurredAt time.Time
}

type handler struct {
	new func() proto.Message
	fn  func(context.Context, pgx.Tx, Meta, proto.Message) error
}

// Subscriber はイベントを受け取り、種類ごとの処理に渡す。
//
// 失敗した処理は間隔を空けてやり直し、上限に達したら kit.dead_letters に隔離する。
// やり直しの間に後のイベントが先に処理されることがあるため、処理は順番に依存させない。
type Subscriber struct {
	name     string
	pool     *pgxpool.Pool
	js       jetstream.JetStream
	log      *slog.Logger
	handlers map[string]handler
	backoff  []time.Duration
}

// NewSubscriber は受信の単位を作る。name はサービスごとに一意にし、後から変えない。
// 変えると、過去のイベントを最初から受け取り直す。
func NewSubscriber(name string, pool *pgxpool.Pool, js jetstream.JetStream, log *slog.Logger) *Subscriber {
	return &Subscriber{
		name: name, pool: pool, js: js, log: log.With("subscriber", name),
		handlers: map[string]handler{},
		backoff:  []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute},
	}
}

// On は T 型のイベントを受けたときの処理を登録する。Run より前に呼ぶ。
// fn は渡された tx だけで書き込む。処理済みの記録と一緒に確定される。
func On[T proto.Message](s *Subscriber, fn func(ctx context.Context, tx pgx.Tx, m Meta, e T) error) {
	var zero T
	mt := zero.ProtoReflect().Type()
	s.handlers[subjectOf(zero)] = handler{
		new: func() proto.Message { return mt.New().Interface() },
		fn: func(ctx context.Context, tx pgx.Tx, m Meta, e proto.Message) error {
			return fn(ctx, tx, m, e.(T))
		},
	}
}

// Run は ctx が終わるまでイベントを処理する。
func (s *Subscriber) Run(ctx context.Context) error {
	if len(s.handlers) == 0 {
		return errors.New("event: 処理が1つも登録されていません")
	}
	c, err := s.js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
		Durable:        s.name,
		FilterSubjects: slices.Sorted(maps.Keys(s.handlers)),
		AckPolicy:      jetstream.AckExplicitPolicy,
		AckWait:        time.Minute,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		MaxDeliver:     -1, // 上限は自分で数え、必ず隔離してから終える
	})
	if err != nil {
		return fmt.Errorf("event: 受信の準備: %w", err)
	}
	msgs, err := c.Messages(jetstream.PullMaxMessages(50))
	if err != nil {
		return fmt.Errorf("event: 受信の開始: %w", err)
	}
	stop := context.AfterFunc(ctx, msgs.Stop)
	defer stop()
	for {
		msg, err := msgs.Next()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("event: 受信: %w", err)
		}
		s.receive(ctx, msg)
	}
}

func (s *Subscriber) receive(ctx context.Context, msg jetstream.Msg) {
	md, err := msg.Metadata()
	if err != nil {
		s.log.ErrorContext(ctx, "メッセージの情報を読めませんでした", "error", err)
		return
	}
	err = s.process(ctx, msg.Subject(), msg.Data(), nil)
	if err == nil {
		s.report(ctx, msg.Ack())
		return
	}
	if ctx.Err() != nil {
		return // 終了中。確認応答をしないので、後で届き直す
	}
	attempt := int(md.NumDelivered)
	log := s.log.With("subject", msg.Subject(), "stream_seq", md.Sequence.Stream, "attempt", attempt, "error", err)
	if attempt <= len(s.backoff) && !errors.Is(err, errMalformed) {
		log.WarnContext(ctx, "イベントの処理に失敗しました。やり直します")
		s.report(ctx, msg.NakWithDelay(s.backoff[attempt-1]))
		return
	}
	if saveErr := s.quarantine(ctx, md.Sequence.Stream, msg, err); saveErr != nil {
		log.ErrorContext(ctx, "イベントを隔離できませんでした。やり直します", "save_error", saveErr)
		s.report(ctx, msg.NakWithDelay(s.backoff[len(s.backoff)-1]))
		return
	}
	log.ErrorContext(ctx, "イベントを隔離しました")
	s.report(ctx, msg.TermWithReason("dead_letters に隔離"))
}

func (s *Subscriber) report(ctx context.Context, err error) {
	if err != nil {
		s.log.WarnContext(ctx, "確認応答を返せませんでした。同じイベントが届き直します", "error", err)
	}
}

var errMalformed = errors.New("event: 形式が不正です")

// process は1件を処理する。処理済みなら何もしない。then は同じトランザクションで最後に実行する。
func (s *Subscriber) process(ctx context.Context, subject string, data []byte, then func(pgx.Tx) error) (err error) {
	h, ok := s.handlers[subject]
	if !ok {
		return fmt.Errorf("%w: %s の処理がありません", errMalformed, subject)
	}
	var env eventv1.Envelope
	if err := proto.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("%w: %w", errMalformed, err)
	}
	if _, err := uuid.Parse(env.GetId()); err != nil {
		return fmt.Errorf("%w: id: %w", errMalformed, err)
	}
	payload := h.new()
	if err := env.GetPayload().UnmarshalTo(payload); err != nil {
		return fmt.Errorf("%w: %w", errMalformed, err)
	}

	ctx = propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{"traceparent": env.GetTraceparent()})
	ctx, span := otel.Tracer("nakamise/event").Start(ctx, "receive "+subject, trace.WithSpanKind(trace.SpanKindConsumer))
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("event: 処理が異常終了しました: %v", r)
		}
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	return postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`INSERT INTO kit.inbox (subscriber, event_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, s.name, env.GetId())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			m := Meta{ID: env.GetId(), Source: env.GetSource(), ShopID: env.GetShopId(), OccurredAt: env.GetOccurredAt().AsTime()}
			if err := h.fn(ctx, tx, m, payload); err != nil {
				return err
			}
		}
		if then != nil {
			return then(tx)
		}
		return nil
	})
}

func (s *Subscriber) quarantine(ctx context.Context, seq uint64, msg jetstream.Msg, cause error) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO kit.dead_letters (subscriber, stream_seq, subject, data, error) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (subscriber, stream_seq) DO UPDATE SET error = EXCLUDED.error, failed_at = now()`,
		s.name, int64(seq), msg.Subject(), msg.Data(), cause.Error())
	return err
}

// ErrDeadLetterNotFound は、指定した隔離済みイベントがないことを表す。
var ErrDeadLetterNotFound = errors.New("event: 隔離したイベントが見つかりません")

// Retry は隔離したイベントを1件やり直す。成功したら隔離から外す。
func (s *Subscriber) Retry(ctx context.Context, deadLetterID int64) error {
	var subject string
	var data []byte
	err := s.pool.QueryRow(ctx,
		`SELECT subject, data FROM kit.dead_letters WHERE id = $1 AND subscriber = $2`, deadLetterID, s.name).Scan(&subject, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDeadLetterNotFound
	}
	if err != nil {
		return err
	}
	return s.process(ctx, subject, data, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM kit.dead_letters WHERE id = $1`, deadLetterID)
		return err
	})
}
