package postgres

import (
	"context"
	"strings"

	"github.com/exaring/otelpgx"
)

// newTracer は、問い合わせと、接続が空くのを待つ時間の追跡を作る。
// 追跡中の処理から呼ばれたときだけ記録するので、送信待ちの確認のような定期処理は残らない。
// 渡した値には個人情報が入りうるため、SQLの文だけを残し、値は残さない。
func newTracer() *otelpgx.Tracer {
	return otelpgx.NewTracer(otelpgx.WithSpanNameCtxFunc(queryName))
}

// queryName は、sqlc が SQL の先頭に付けた名前を返す。なければ SELECT などの最初の語を返す。
func queryName(ctx context.Context, sql string) string {
	if rest, ok := strings.CutPrefix(sql, "-- name: "); ok {
		if name, _, ok := strings.Cut(rest, " "); ok {
			return name
		}
	}
	return otelpgx.SQLOperationName(ctx, sql)
}
