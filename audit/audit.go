// Package audit は、誰がいつ何を変えたかを記録する。
package audit

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
)

// Entry は1件の操作。
type Entry struct {
	ShopID string
	Action string // 例: "reservation.confirm"
	Target string // 変更した対象のID
	Detail any    // 変更前後の値など。個人情報は入れない
}

// Record は操作を記録する。業務データの変更と同じ tx を渡す。
// ctx に呼び出し元がいないとき（イベントや定期処理）は system として残す。
func Record(ctx context.Context, tx pgx.Tx, e Entry) error {
	kind, id := "system", "system"
	if p, ok := authn.FromContext(ctx); ok {
		kind, id = string(p.Kind), p.Subject
	}
	detail := []byte("{}")
	if e.Detail != nil {
		var err error
		if detail, err = json.Marshal(e.Detail); err != nil {
			return fmt.Errorf("audit: 詳細の変換: %w", err)
		}
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO kit.audit_log (actor_kind, actor_id, shop_id, action, target, detail)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		kind, id, e.ShopID, e.Action, e.Target, detail)
	if err != nil {
		return fmt.Errorf("audit: 記録: %w", err)
	}
	return nil
}
