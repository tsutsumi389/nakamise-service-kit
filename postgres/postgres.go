// Package postgres は接続、トランザクション、共通テーブルの作成を担う。
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// Open は接続プールを作り、接続できることを確かめる。
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("postgres: 接続設定: %w", err)
	}
	cfg.ConnConfig.Tracer = newTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: 接続設定: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: 接続: %w", err)
	}
	return pool, nil
}

// InTx は fn を1つのトランザクションで実行する。fn がエラーを返すと取り消す。
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, fn)
}

//go:embed migrations/*.sql
var kitMigrations embed.FS

// Migrate は、共通テーブルとサービスのテーブルを最新にする。
// service には、直下に .sql を置いた FS を渡す。複数台が同時に起動しても1台だけが実行する。
func Migrate(ctx context.Context, pool *pgxpool.Pool, service fs.FS) error {
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	kit, err := fs.Sub(kitMigrations, "migrations")
	if err != nil {
		return err
	}
	if err := up(ctx, db, kit, "kit_schema_version"); err != nil {
		return fmt.Errorf("postgres: 共通テーブルの作成: %w", err)
	}
	if service == nil {
		return nil
	}
	if err := up(ctx, db, service, "schema_version"); err != nil {
		return fmt.Errorf("postgres: サービスのテーブルの作成: %w", err)
	}
	return nil
}

func up(ctx context.Context, db *sql.DB, dir fs.FS, table string) error {
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, dir,
		goose.WithTableName(table), goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}
