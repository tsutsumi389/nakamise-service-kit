package event

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	samplev1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/sample/v1"

	"github.com/tsutsumi389/nakamise-service-kit/internal/testenv"
	"github.com/tsutsumi389/nakamise-service-kit/postgres"
)

var discard = slog.New(slog.DiscardHandler)

type confirmed = samplev1.ReservationConfirmed

func setup(t *testing.T) (*pgxpool.Pool, jetstream.JetStream) {
	t.Helper()
	pool, js := testenv.DB(t, nil), testenv.NATS(t)
	if err := EnsureStream(t.Context(), js); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `CREATE TABLE seen (id text)`); err != nil {
		t.Fatal(err)
	}
	return pool, js
}

// どのサービスにも保存先の設定を変える権限はないので、すでにあれば触らない。
func TestEnsureStreamKeepsExisting(t *testing.T) {
	js := testenv.NATS(t)
	config := jetstream.StreamConfig{Name: streamName, Subjects: []string{subjectAll}, MaxMsgs: 7, Storage: jetstream.FileStorage}
	if _, err := js.CreateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStream(t.Context(), js); err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(t.Context(), streamName)
	if err != nil || s.CachedInfo().Config.MaxMsgs != 7 {
		t.Fatalf("保存先の設定が変わりました: %v", err)
	}
}

func TestEventsCannotBeErased(t *testing.T) {
	_, js := setup(t)
	s, err := js.Stream(t.Context(), streamName)
	if err != nil {
		t.Fatal(err)
	}
	if s.Purge(t.Context()) == nil {
		t.Fatal("保存したイベントを消せます")
	}
}

func start(t *testing.T, runs ...func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, len(runs))
	for _, run := range runs {
		go func() { done <- run(ctx) }()
	}
	t.Cleanup(func() {
		cancel()
		for range runs {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
}

func add(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	err := postgres.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		return NewOutbox("sample").Add(t.Context(), tx, "shop-a", time.Now(), &confirmed{ReservationId: id})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, pool *pgxpool.Pool, query string) (n int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func insertSeen(ctx context.Context, tx pgx.Tx, _ Meta, e *confirmed) error {
	_, err := tx.Exec(ctx, `INSERT INTO seen VALUES ($1)`, e.GetReservationId())
	return err
}

func fast(s *Subscriber) *Subscriber {
	s.backoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	return s
}

func TestDelivery(t *testing.T) {
	pool, js := setup(t)
	var meta atomic.Pointer[Meta]
	s := NewSubscriber("test", pool, js, discard)
	On(s, func(ctx context.Context, tx pgx.Tx, m Meta, e *confirmed) error {
		meta.Store(&m)
		return insertSeen(ctx, tx, m, e)
	})
	// Relay を2台動かしても二重に処理しない。
	start(t, NewRelay(pool, js, discard).Run, NewRelay(pool, js, discard).Run, s.Run)
	for range 250 {
		add(t, pool, "r")
	}
	testenv.Eventually(t, "250件の処理", func() bool { return count(t, pool, `SELECT count(*) FROM seen`) >= 250 })
	testenv.Eventually(t, "すべて送信済み", func() bool {
		return count(t, pool, `SELECT count(*) FROM kit.outbox WHERE published_at IS NULL`) == 0
	})
	if n := count(t, pool, `SELECT count(*) FROM seen`); n != 250 {
		t.Fatalf("got %d件", n)
	}
	if m := meta.Load(); m.ShopID != "shop-a" || m.Source != "sample" || m.OccurredAt.IsZero() {
		t.Fatalf("got %+v", m)
	}
}

func TestRolledBackEventIsNotStored(t *testing.T) {
	pool, _ := setup(t)
	boom := errors.New("boom")
	err := postgres.InTx(t.Context(), pool, func(tx pgx.Tx) error {
		if err := NewOutbox("sample").Add(t.Context(), tx, "shop-a", time.Now(), &confirmed{}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || count(t, pool, `SELECT count(*) FROM kit.outbox`) != 0 {
		t.Fatalf("取り消した変更のイベントが残りました: %v", err)
	}
}

func TestSameEventIsProcessedOnce(t *testing.T) {
	pool, js := setup(t)
	s := NewSubscriber("test", pool, js, discard)
	On(s, insertSeen)
	add(t, pool, "r1")
	var data []byte
	var subject string
	if err := pool.QueryRow(t.Context(), `SELECT subject, data FROM kit.outbox`).Scan(&subject, &data); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.process(t.Context(), subject, data, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM seen`); n != 1 {
		t.Fatalf("got %d件", n)
	}
}

func TestRetryThenSucceed(t *testing.T) {
	pool, js := setup(t)
	var calls atomic.Int32
	s := fast(NewSubscriber("test", pool, js, discard))
	On(s, func(ctx context.Context, tx pgx.Tx, m Meta, e *confirmed) error {
		if err := insertSeen(ctx, tx, m, e); err != nil {
			return err
		}
		switch calls.Add(1) {
		case 1:
			return errors.New("一時的な失敗")
		case 2:
			panic("異常終了")
		}
		return nil
	})
	add(t, pool, "r1")
	start(t, NewRelay(pool, js, discard).Run, s.Run)
	testenv.Eventually(t, "3回目で成功", func() bool { return count(t, pool, `SELECT count(*) FROM seen`) == 1 })
	if calls.Load() != 3 || count(t, pool, `SELECT count(*) FROM kit.dead_letters`) != 0 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestDeadLetterAndRetry(t *testing.T) {
	pool, js := setup(t)
	var fixed atomic.Bool
	s := fast(NewSubscriber("test", pool, js, discard))
	On(s, func(ctx context.Context, tx pgx.Tx, m Meta, e *confirmed) error {
		if e.GetReservationId() == "bad" && !fixed.Load() {
			return errors.New("処理できない")
		}
		return insertSeen(ctx, tx, m, e)
	})
	add(t, pool, "bad")
	add(t, pool, "good")
	if _, err := js.Publish(t.Context(), subjectOf(&confirmed{}), []byte("壊れたデータ")); err != nil {
		t.Fatal(err)
	}
	start(t, NewRelay(pool, js, discard).Run, s.Run)
	testenv.Eventually(t, "2件の隔離と1件の成功", func() bool {
		return count(t, pool, `SELECT count(*) FROM kit.dead_letters`) == 2 && count(t, pool, `SELECT count(*) FROM seen`) == 1
	})

	var id int64
	if err := pool.QueryRow(t.Context(), `SELECT id FROM kit.dead_letters WHERE error LIKE '%処理できない%'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := s.Retry(t.Context(), id); err == nil {
		t.Fatal("直す前のやり直しは失敗するはずです")
	}
	fixed.Store(true)
	if err := s.Retry(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := s.Retry(t.Context(), id); !errors.Is(err, ErrDeadLetterNotFound) {
		t.Fatalf("got %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM seen`); n != 2 {
		t.Fatalf("got %d件", n)
	}
}
