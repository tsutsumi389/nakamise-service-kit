// Package testkit は、本物の PostgreSQL と NATS を使うテストを助ける。
package testkit

import (
	"context"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/tsutsumi389/nakamise-service-kit/event"
	"github.com/tsutsumi389/nakamise-service-kit/internal/testenv"
)

// DB はテスト専用の空のデータベースを作り、テーブルを用意する。
// TEST_DATABASE_URL がないと、手元では飛ばし、CIでは失敗にする。
func DB(t *testing.T, migrations fs.FS) *pgxpool.Pool {
	t.Helper()
	return testenv.DB(t, migrations)
}

// NATS はテストの中で NATS を起動し、イベントの保存先を用意する。
func NATS(t *testing.T) jetstream.JetStream {
	t.Helper()
	js := testenv.NATS(t)
	if err := event.EnsureStream(context.Background(), js); err != nil {
		t.Fatal(err)
	}
	return js
}

// Eventually は cond が true になるまで最大10秒待つ。
func Eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	testenv.Eventually(t, what, cond)
}
