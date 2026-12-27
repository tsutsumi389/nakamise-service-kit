-- +goose Up
CREATE SCHEMA kit;

-- 送信予定のイベント。業務データと同じトランザクションで書く。
CREATE TABLE kit.outbox (
    seq          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_id     uuid NOT NULL UNIQUE,
    subject      text NOT NULL,
    data         bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz
);
CREATE INDEX outbox_unpublished ON kit.outbox (seq) WHERE published_at IS NULL;
CREATE INDEX outbox_published ON kit.outbox (published_at) WHERE published_at IS NOT NULL;

-- 処理済みのイベント。二重処理を防ぐ。
CREATE TABLE kit.inbox (
    subscriber   text NOT NULL,
    event_id     uuid NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (subscriber, event_id)
);

-- 処理できず隔離したメッセージ。
CREATE TABLE kit.dead_letters (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    subscriber text NOT NULL,
    stream_seq bigint NOT NULL,
    subject    text NOT NULL,
    data       bytea NOT NULL,
    error      text NOT NULL,
    failed_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscriber, stream_seq)
);

-- 操作の記録。追記だけを許す。
CREATE TABLE kit.audit_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    actor_kind  text NOT NULL,
    actor_id    text NOT NULL,
    shop_id     text NOT NULL,
    action      text NOT NULL,
    target      text NOT NULL,
    detail      jsonb NOT NULL
);
CREATE INDEX audit_log_shop ON kit.audit_log (shop_id, occurred_at DESC);

-- +goose StatementBegin
CREATE FUNCTION kit.reject_audit_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_log は変更も削除もできません';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON kit.audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION kit.reject_audit_change();

-- +goose Down
DROP SCHEMA kit CASCADE;
