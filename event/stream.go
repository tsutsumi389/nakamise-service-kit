// Package event は、サービス間のイベントを失わず、二重に処理せずに届ける。
//
// 送信側は Add で業務データと同じトランザクションに書き、Relay が NATS へ送る。
// 受信側は Subscriber が、処理済みの記録と業務データを同じトランザクションで書く。
package event

import (
	"context"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
)

const (
	streamName    = "NAKAMISE_EVENTS"
	subjectPrefix = "nakamise.events."
	subjectAll    = subjectPrefix + ">"
)

// EnsureStream は、イベントの保存先がなければ作る。後から加わるサービスが読み直せるよう、期限なしで残す。
// すでにあれば設定を変えない。どのサービスにも、設定を変えて過去のイベントを消す権限を持たせないため。
func EnsureStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.Stream(ctx, streamName)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		_, err = js.CreateStream(ctx, jetstream.StreamConfig{
			Name:       streamName,
			Subjects:   []string{subjectAll},
			Storage:    jetstream.FileStorage,
			Retention:  jetstream.LimitsPolicy,
			Discard:    jetstream.DiscardNew,
			DenyDelete: true,
			DenyPurge:  true,
		})
	}
	if err != nil {
		return fmt.Errorf("event: ストリームの用意: %w", err)
	}
	return nil
}

func subjectOf(m proto.Message) string {
	return subjectPrefix + string(m.ProtoReflect().Descriptor().FullName())
}
