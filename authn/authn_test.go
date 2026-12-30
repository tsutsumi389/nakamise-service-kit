package authn_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
)

func TestRequireShop(t *testing.T) {
	seller := &authn.Principal{Subject: "u1", Kind: authn.KindSeller, ShopIDs: []string{"shop-a", "shop-b"}}
	cases := []struct {
		name string
		p    *authn.Principal
		shop string
		want connect.Code // 0 は許可
	}{
		{"自分の店舗", seller, "shop-b", 0},
		{"他の店舗", seller, "shop-c", connect.CodePermissionDenied},
		{"店舗IDなし", seller, "", connect.CodeInvalidArgument},
		{"会員", &authn.Principal{Kind: authn.KindMember, ShopIDs: []string{"shop-a"}}, "shop-a", connect.CodePermissionDenied},
		{"運営スタッフ", &authn.Principal{Kind: authn.KindStaff}, "shop-c", 0},
		{"他のサービス", &authn.Principal{Kind: authn.KindService}, "shop-c", connect.CodePermissionDenied},
		{"未ログイン", nil, "shop-a", connect.CodeUnauthenticated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			if c.p != nil {
				ctx = authn.WithPrincipal(ctx, *c.p)
			}
			err := authn.RequireShop(ctx, c.shop)
			if c.want == 0 && err != nil || c.want != 0 && connect.CodeOf(err) != c.want {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestRequireShopOrStaff(t *testing.T) {
	for _, c := range []struct {
		name string
		p    authn.Principal
		ok   bool
	}{
		{"自分の店舗", authn.Principal{Kind: authn.KindSeller, ShopIDs: []string{"shop-a"}}, true},
		{"他の店舗", authn.Principal{Kind: authn.KindSeller, ShopIDs: []string{"shop-b"}}, false},
		{"担当の運営", authn.Principal{Kind: authn.KindStaff, Roles: []string{"accountant"}}, true},
		{"担当でない運営", authn.Principal{Kind: authn.KindStaff, Roles: []string{"support"}}, false},
		{"役割を名乗る出店者", authn.Principal{Kind: authn.KindSeller, Roles: []string{"accountant"}}, false},
		{"他のサービス", authn.Principal{Kind: authn.KindService, Roles: []string{"accountant"}}, false},
	} {
		if err := authn.RequireShopOrStaff(authn.WithPrincipal(t.Context(), c.p), "shop-a", "accountant", "admin"); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestRequireRole(t *testing.T) {
	ctx := authn.WithPrincipal(t.Context(), authn.Principal{Kind: authn.KindStaff, Roles: []string{"support"}})
	if err := authn.RequireRole(ctx, "finance", "support"); err != nil {
		t.Fatal(err)
	}
	if err := authn.RequireRole(ctx, "finance"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal(err)
	}
}

const issuer, audience = "https://issuer.test", "nakamise"

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sign(t *testing.T, key *ecdsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]any{
		"iss": issuer, "aud": audience, "sub": "u1", "exp": time.Now().Add(time.Hour).Unix(),
		"nakamise_kind": "seller", "nakamise_shop_ids": []string{"shop-a"},
	}
	for k, v := range claims {
		base[k] = v
	}
	tok, err := jwt.Signed(s).Claims(base).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestMiddleware(t *testing.T) {
	key := newKey(t)
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k1", Algorithm: "ES256", Use: "sig"}}})
	}))
	defer jwks.Close()
	v, err := authn.NewOIDCVerifier(context.Background(), authn.OIDCConfig{Issuer: issuer, JWKSURL: jwks.URL, Audience: audience})
	if err != nil {
		t.Fatal(err)
	}
	var got authn.Principal
	h := authn.Middleware(v)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = authn.FromContext(r.Context())
	}))
	cases := []struct {
		name, header string
		want         int
	}{
		{"有効", "Bearer " + sign(t, key, nil), 200},
		{"ヘッダーなし", "", 401},
		{"別の方式", "Basic abc", 401},
		{"期限切れ", "Bearer " + sign(t, key, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), 401},
		{"別の発行元", "Bearer " + sign(t, key, map[string]any{"iss": "https://evil.test"}), 401},
		{"別の宛先", "Bearer " + sign(t, key, map[string]any{"aud": "other"}), 401},
		{"別の鍵", "Bearer " + sign(t, newKey(t), nil), 401},
		{"不明な種類", "Bearer " + sign(t, key, map[string]any{"nakamise_kind": "root"}), 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/x", nil)
			r.Header.Set("Content-Type", "application/json")
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body, c.want)
			}
		})
	}
	if got.Subject != "u1" || got.Kind != authn.KindSeller || len(got.ShopIDs) != 1 || got.ShopIDs[0] != "shop-a" {
		t.Fatalf("got %+v", got)
	}
}

func TestRequireKindAndStaffRole(t *testing.T) {
	staff := authn.WithPrincipal(t.Context(), authn.Principal{Kind: authn.KindStaff, Roles: []string{"admin"}})
	// 出店者が運営と同じ名前の役割を持っていても、運営の操作はできない。
	seller := authn.WithPrincipal(t.Context(), authn.Principal{Kind: authn.KindSeller, Roles: []string{"admin"}})
	cases := []struct {
		name string
		err  error
		want connect.Code // 0 は許可
	}{
		{"種類が一致", authn.RequireKind(staff, authn.KindService, authn.KindStaff), 0},
		{"種類が違う", authn.RequireKind(seller, authn.KindService), connect.CodePermissionDenied},
		{"種類の確認で未ログイン", authn.RequireKind(t.Context(), authn.KindService), connect.CodeUnauthenticated},
		{"運営の役割", authn.RequireStaffRole(staff, "admin"), 0},
		{"運営だが役割がない", authn.RequireStaffRole(staff, "finance"), connect.CodePermissionDenied},
		{"運営による店舗の変更", authn.RequireSeller(staff, "a"), connect.CodePermissionDenied},
		{"所属しない店舗の変更", authn.RequireSeller(seller, "a"), connect.CodePermissionDenied},
		{"出店者の同名の役割", authn.RequireStaffRole(seller, "admin"), connect.CodePermissionDenied},
	}
	for _, c := range cases {
		if c.want == 0 && c.err != nil || c.want != 0 && connect.CodeOf(c.err) != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.err, c.want)
		}
	}
}

func TestRequireService(t *testing.T) {
	for _, c := range []struct {
		p    authn.Principal
		want connect.Code
	}{
		{authn.Principal{Kind: authn.KindService, Subject: "order"}, 0},
		{authn.Principal{Kind: authn.KindService, Subject: "search"}, connect.CodePermissionDenied},
		{authn.Principal{Kind: authn.KindMember, Subject: "order"}, connect.CodePermissionDenied},
	} {
		err := authn.RequireService(authn.WithPrincipal(t.Context(), c.p), "order", "accounting")
		if c.want == 0 && err != nil || c.want != 0 && connect.CodeOf(err) != c.want {
			t.Errorf("%+v: got %v", c.p, err)
		}
	}
}
