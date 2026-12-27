package authn

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/coreos/go-oidc/v3/oidc"
)

// Verifier はアクセストークンを検証する。
type Verifier interface {
	Verify(ctx context.Context, token string) (Principal, error)
}

// OIDCConfig は OpenID Connect の発行元の設定。
type OIDCConfig struct {
	Issuer   string // トークンの iss
	JWKSURL  string // 署名検証用の公開鍵の取得先
	Audience string // トークンの aud に含まれるべき値
}

type oidcVerifier struct{ v *oidc.IDTokenVerifier }

// NewOIDCVerifier は、JWT の署名、発行元、宛先、期限を検証する Verifier を作る。
// ctx は公開鍵の取得に使い続けるため、サービスの終了まで有効なものを渡す。
func NewOIDCVerifier(ctx context.Context, c OIDCConfig) (Verifier, error) {
	if c.Issuer == "" || c.JWKSURL == "" || c.Audience == "" {
		return nil, errors.New("authn: Issuer、JWKSURL、Audience は必須です")
	}
	keys := oidc.NewRemoteKeySet(ctx, c.JWKSURL)
	return &oidcVerifier{v: oidc.NewVerifier(c.Issuer, keys, &oidc.Config{
		ClientID:             c.Audience,
		SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256, oidc.EdDSA},
	})}, nil
}

// claims は nakamise 独自の項目。ログイン基盤がトークンに加える。
type claims struct {
	Kind    Kind     `json:"nakamise_kind"`
	ShopIDs []string `json:"nakamise_shop_ids"`
	Roles   []string `json:"nakamise_roles"`
}

func (o *oidcVerifier) Verify(ctx context.Context, token string) (Principal, error) {
	t, err := o.v.Verify(ctx, token)
	if err != nil {
		return Principal{}, fmt.Errorf("authn: トークンの検証: %w", err)
	}
	var c claims
	if err := t.Claims(&c); err != nil {
		return Principal{}, fmt.Errorf("authn: トークンの読み取り: %w", err)
	}
	if t.Subject == "" || !c.Kind.valid() {
		return Principal{}, errors.New("authn: sub または nakamise_kind が不正です")
	}
	return Principal{Subject: t.Subject, Kind: c.Kind, ShopIDs: c.ShopIDs, Roles: c.Roles}, nil
}

// Middleware は、有効なトークンのない要求を拒否し、呼び出し元を ctx に入れる。
func Middleware(v Verifier) func(http.Handler) http.Handler {
	ew := connect.NewErrorWriter()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !strings.EqualFold(scheme, "Bearer") || token == "" {
				_ = ew.Write(w, r, unauthenticated())
				return
			}
			p, err := v.Verify(r.Context(), token)
			if err != nil {
				_ = ew.Write(w, r, unauthenticated())
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
		})
	}
}
