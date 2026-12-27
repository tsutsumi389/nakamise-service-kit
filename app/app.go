// Package app は、全サービスに共通する起動の手順をまとめる。
package app

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
	"github.com/tsutsumi389/nakamise-service-kit/config"
	"github.com/tsutsumi389/nakamise-service-kit/event"
	"github.com/tsutsumi389/nakamise-service-kit/postgres"
	"github.com/tsutsumi389/nakamise-service-kit/server"
	"github.com/tsutsumi389/nakamise-service-kit/telemetry"
)

// App は、起動に必要なものを用意し終えたサービス。
type App struct {
	Name   string
	Log    *slog.Logger
	DB     *pgxpool.Pool
	JS     jetstream.JetStream
	Server *server.Server
	runs   []func(context.Context) error
}

// Go は、サービスの終了まで動かす処理を加える（例: Subscriber.Run）。
func (a *App) Go(run func(context.Context) error) { a.runs = append(a.runs, run) }

// Run は、加えた処理をすべて動かす。1つがエラーで終わると、残りも止める。
func (a *App) Run(ctx context.Context) error { return server.RunAll(ctx, a.runs...) }

// Main は設定を読み、setup でAPIと受信処理を登録し、終了の合図まで動かす。
//
// 使う環境変数: DATABASE_URL、NATS_URL、AUTH_ISSUER、AUTH_JWKS_URL、AUTH_AUDIENCE（以上は必須）、
// PORT（既定は 8080）、OTEL_EXPORTER_OTLP_ENDPOINT。
func Main(name string, migrations fs.FS, setup func(a *App) error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, name, migrations, setup); err != nil {
		slog.Error("サービスを終了します", "service", name, "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, name string, migrations fs.FS, setup func(a *App) error) error {
	env := map[string]string{}
	for _, key := range []string{"DATABASE_URL", "NATS_URL", "AUTH_ISSUER", "AUTH_JWKS_URL", "AUTH_AUDIENCE"} {
		v, err := config.Require(key)
		if err != nil {
			return err
		}
		env[key] = v
	}

	log, shutdown, err := telemetry.Setup(ctx, name)
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdown(sctx)
	}()

	db, err := postgres.Open(ctx, env["DATABASE_URL"])
	if err != nil {
		return err
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, migrations); err != nil {
		return err
	}

	nc, err := nats.Connect(env["NATS_URL"], nats.Name(name), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("app: NATS への接続: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	if err := event.EnsureStream(ctx, js); err != nil {
		return err
	}

	verifier, err := authn.NewOIDCVerifier(ctx, authn.OIDCConfig{
		Issuer: env["AUTH_ISSUER"], JWKSURL: env["AUTH_JWKS_URL"], Audience: env["AUTH_AUDIENCE"],
	})
	if err != nil {
		return err
	}
	srv, err := server.New(":"+config.Get("PORT", "8080"), verifier, log, db.Ping)
	if err != nil {
		return err
	}

	a := &App{Name: name, Log: log, DB: db, JS: js, Server: srv}
	a.Go(srv.Run)
	a.Go(event.NewRelay(db, js, log).Run)
	if err := setup(a); err != nil {
		return err
	}
	log.InfoContext(ctx, "サービスを開始しました")
	return a.Run(ctx)
}
