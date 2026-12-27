package audit_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tsutsumi389/nakamise-service-kit/audit"
	"github.com/tsutsumi389/nakamise-service-kit/authn"
	"github.com/tsutsumi389/nakamise-service-kit/postgres"
	"github.com/tsutsumi389/nakamise-service-kit/testkit"
)

func TestRecord(t *testing.T) {
	pool := testkit.DB(t, nil)
	ctx := authn.WithPrincipal(t.Context(), authn.Principal{Subject: "u1", Kind: authn.KindSeller})
	err := postgres.InTx(ctx, pool, func(tx pgx.Tx) error {
		return audit.Record(ctx, tx, audit.Entry{ShopID: "shop-a", Action: "x.update", Target: "1", Detail: map[string]int{"after": 2}})
	})
	if err != nil {
		t.Fatal(err)
	}
	var kind, actor, detail string
	if err := pool.QueryRow(ctx, `SELECT actor_kind, actor_id, detail->>'after' FROM kit.audit_log`).Scan(&kind, &actor, &detail); err != nil {
		t.Fatal(err)
	}
	if kind != "seller" || actor != "u1" || detail != "2" {
		t.Fatalf("got %s %s %s", kind, actor, detail)
	}
	for _, q := range []string{`UPDATE kit.audit_log SET actor_id = 'x'`, `DELETE FROM kit.audit_log`, `TRUNCATE kit.audit_log`} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Errorf("変更できてしまいました: %s", q)
		}
	}
}
