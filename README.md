# nakamise-service-kit

nakamise の全サービスが使う Go の共通部品です。業務ルールは置きません。

| パッケージ | 役割 |
|---|---|
| `app` | 全サービスに共通する起動の手順 |
| `authn` | トークンの検証と、店舗単位のアクセス制御（`RequireShop`） |
| `event` | イベントの送受信。送信漏れと二重処理を防ぐ |
| `audit` | 誰が何を変えたかの記録。追記だけを許す |
| `client` | 他のサービスのAPIを、サービスとして呼ぶ設定。トークンの使い回しと取り直し |
| `postgres` | 接続、トランザクション、テーブルの作成 |
| `server` | APIの公開、エラーの隠蔽、安全な終了 |
| `web` | 画面の配信と、ログインの保持。APIへの要求にトークンを付けて渡す |
| `telemetry` | JSON のログと処理の追跡。DBの問い合わせも追跡に入る（渡した値は残さない） |
| `config` | 環境変数の読み取り |
| `testkit` | 本物の PostgreSQL と NATS を使うテストの補助 |

## イベントの約束

- `Outbox.Add` には、業務データの変更と同じトランザクションを渡します。
- 受け取る処理は、渡されたトランザクションだけで書き込みます。同じイベントが2回届いても、反映は1回です。
- 届く順番は保証しません。処理を順番に依存させないでください。
- 5回やり直しても失敗したイベントは `kit.dead_letters` に移ります。原因を直してから `Subscriber.Retry` でやり直します。

## 店舗のデータを守る

`shop_id` を受け取るAPIは、データに触る前に必ず `authn.RequireShop(ctx, shopID)` を呼びます。
IDだけで取得したデータも、返す前に、そのデータの店舗で確かめます。

トークンには次の項目が必要です。

- `nakamise_kind`: `guest`、`member`、`seller`、`staff`、`service` のどれか
- `nakamise_shop_ids`: 出店者が所属する店舗のID
- `nakamise_roles`: 役割

## 確認

```sh
export TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:5432/postgres
make check
```
