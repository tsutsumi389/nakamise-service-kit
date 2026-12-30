// Package authn は、呼び出し元の確認と、店舗単位のアクセス制御を担う。
package authn

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
)

// Kind は呼び出し元の種類。
type Kind string

const (
	KindGuest   Kind = "guest"   // ログインしていないお客さま
	KindMember  Kind = "member"  // 購入する会員
	KindSeller  Kind = "seller"  // 出店者
	KindStaff   Kind = "staff"   // モールの運営スタッフ
	KindService Kind = "service" // 他のサービス
)

func (k Kind) valid() bool {
	switch k {
	case KindGuest, KindMember, KindSeller, KindStaff, KindService:
		return true
	}
	return false
}

// Principal は確認済みの呼び出し元。
type Principal struct {
	Subject string
	Kind    Kind
	ShopIDs []string // 出店者が所属する店舗
	Roles   []string
}

type contextKey struct{}

// WithPrincipal は呼び出し元を ctx に入れる。
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// FromContext は確認済みの呼び出し元を返す。
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(Principal)
	return p, ok
}

func unauthenticated() error {
	return connect.NewError(connect.CodeUnauthenticated, errors.New("ログインが必要です"))
}

func forbidden() error {
	return connect.NewError(connect.CodePermissionDenied, errors.New("この操作は許可されていません"))
}

// RequireShop は、呼び出し元が shopID の店舗のデータを扱えるかを確かめる。
//
// 出店者は所属する店舗だけを、運営スタッフは全店舗を扱える。
// 運営スタッフの操作を役割で絞るときは RequireShopOrStaff を使う。
// 他のサービスは扱えない。使わせるAPIでは、先に RequireService で名前を挙げて絞る。
func RequireShop(ctx context.Context, shopID string) error {
	p, ok := FromContext(ctx)
	if !ok {
		return unauthenticated()
	}
	if shopID == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("shop_id は必須です"))
	}
	switch p.Kind {
	case KindStaff:
		return nil
	case KindSeller:
		if slices.Contains(p.ShopIDs, shopID) {
			return nil
		}
	}
	return forbidden()
}

// RequireRole は、呼び出し元が roles のどれかを持つかを確かめる。
func RequireRole(ctx context.Context, roles ...string) error {
	p, ok := FromContext(ctx)
	if !ok {
		return unauthenticated()
	}
	for _, r := range roles {
		if slices.Contains(p.Roles, r) {
			return nil
		}
	}
	return forbidden()
}

// RequireKind は、呼び出し元の種類が kinds のどれかであるかを確かめる。
func RequireKind(ctx context.Context, kinds ...Kind) error {
	p, ok := FromContext(ctx)
	if !ok {
		return unauthenticated()
	}
	if slices.Contains(kinds, p.Kind) {
		return nil
	}
	return forbidden()
}

// RequireStaffRole は、呼び出し元が roles のどれかを持つ運営スタッフであるかを確かめる。
func RequireStaffRole(ctx context.Context, roles ...string) error {
	if err := RequireKind(ctx, KindStaff); err != nil {
		return err
	}
	return RequireRole(ctx, roles...)
}

// RequireSeller は、呼び出し元が shopID の店舗に所属する出店者であるかを確かめる。
// 店舗の内容を変える操作に使う。運営スタッフも通すときは RequireShop を使う。
func RequireSeller(ctx context.Context, shopID string) error {
	if err := RequireKind(ctx, KindSeller); err != nil {
		return err
	}
	return RequireShop(ctx, shopID)
}

// RequireShopOrStaff は、呼び出し元が shopID の店舗に所属する出店者か、roles のどれかを持つ運営スタッフであるかを確かめる。
// お金や個人情報のように、運営の中でも担当の人だけが見るデータに使う。
func RequireShopOrStaff(ctx context.Context, shopID string, roles ...string) error {
	if err := RequireShop(ctx, shopID); err != nil {
		return err
	}
	if p, _ := FromContext(ctx); p.Kind == KindStaff {
		return RequireRole(ctx, roles...)
	}
	return nil
}

// RequireService は、呼び出し元が names のどれかのサービスであるかを確かめる。
// お金や在庫を動かすAPIと、個人情報を返すAPIに使う。1つのサービスが乗っ取られても、ほかのAPIまでは使えないようにする。
func RequireService(ctx context.Context, names ...string) error {
	if err := RequireKind(ctx, KindService); err != nil {
		return err
	}
	if p, _ := FromContext(ctx); !slices.Contains(names, p.Subject) {
		return forbidden()
	}
	return nil
}
