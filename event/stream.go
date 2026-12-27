// Package event は、サービス間のイベントを失わず、二重に処理せずに届ける。
//
// 送信側は Add で業務データと同じトランザクションに書き、Relay が NATS へ送る。
// 受信側は Subscriber が、処理済みの記録と業務データを同じトランザクションで書く。
package event

import (
	"context"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"
)

const (
	streamName    = "NAKAMISE_EVENTS"
	subjectPrefix = "nakamise.events."
	subjectAll    = subjectPrefix + ">"
)

// EnsureStream はイベントの保存先を用意する。後から加わるサービスが読み直せるよう、期限なしで残す。
func EnsureStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      streamName,
		Subjects:  []string{subjectAll},
		Storage:   jetstream.FileStorage,
		Retention: jetstream.LimitsPolicy,
		Discard:   jetstream.DiscardNew,
	})
	if err != nil {
		return fmt.Errorf("event: ストリームの用意: %w", err)
	}
	return nil
}

func subjectOf(m proto.Message) string {
	return subjectPrefix + string(m.ProtoReflect().Descriptor().FullName())
}
