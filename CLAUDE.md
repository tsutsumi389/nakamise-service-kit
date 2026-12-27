# nakamise-service-kit

@README.md

## 検査

```sh
docker run -d --name nakamise-test-db -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:5432:5432 postgres:18-alpine
export TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:5432/postgres
make check
go test -race -run TestName ./event  # 1つだけ試す
```

- `TEST_DATABASE_URL` がないと、DBを使うテストは失敗せずに飛ばされます。設定せずに「テストが通った」と判断しないでください。
- 2回目からは `docker start nakamise-test-db` で動きます。Docker が使えない環境では、PostgreSQL 16 以上を直接動かしても構いません。
- NATS はテストの中で起動するので、用意は要りません。

## 直すときの注意

- 全サービスが使うので、公開している関数や型の形をむやみに変えません。変えるときは、使っているサービスも直します。
- 特定のサービスの業務ルールは置きません。2つ以上のサービスで要るものだけを置きます。
- `postgres/migrations` は、各サービスのDBに `kit` スキーマを作ります。適用済みのファイルは変えず、新しい番号で足します。
- エラーの中身、トークン、個人情報を、呼び出し元への返答やログに出しません。
- `testkit` の中身は `internal/testenv` にあります。`event` のテストからも使うため、`testenv` は `event` に依存させません。
- コメント、エラーの文、コミットの文は日本語で書きます。

## 使う側への反映

main に入った後、各サービスで `go get github.com/tsutsumi389/nakamise-service-kit@<コミットID>` を実行します。版は、タグではなくコミットIDで指定します。
新しく作るサービスにも使うときは、nakamise-service-template の `go.mod` も上げます。
