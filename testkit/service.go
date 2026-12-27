package testkit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"github.com/tsutsumi389/nakamise-service-kit/app"
	"github.com/tsutsumi389/nakamise-service-kit/authn"
	"github.com/tsutsumi389/nakamise-service-kit/event"
	"github.com/tsutsumi389/nakamise-service-kit/server"
)

// Serve は、本物の PostgreSQL と NATS につないだサービスを動かし、そのURLを返す。
// 呼び出し元は As で決める。
func Serve(t *testing.T, migrations fs.FS, setup func(*app.App) error) (*app.App, string) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	pool, js := DB(t, migrations), NATS(t)
	srv, err := server.New("", principalVerifier{}, log, pool.Ping)
	if err != nil {
		t.Fatal(err)
	}
	a := &app.App{Name: "test", Log: log, DB: pool, JS: js, Server: srv}
	a.Go(event.NewRelay(pool, js, log).Run)
	if err := setup(a); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return a, ts.URL
}

// As は、p として要求を送るクライアントの設定を返す。Serve で動かしたサービスだけに使える。
func As(p authn.Principal) connect.ClientOption {
	b, err := json.Marshal(p)
	if err != nil {
		panic(err) // 文字列だけの構造体なので起きない
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+token)
			return next(ctx, req)
		}
	}))
}

// principalVerifier は、As が作ったトークンをそのまま信じる。
type principalVerifier struct{}

func (principalVerifier) Verify(_ context.Context, token string) (p authn.Principal, err error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(b, &p)
}
