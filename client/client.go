// Package client は、他のサービスのAPIをこのサービスとして呼ぶ。
package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
)

const (
	callTimeout   = 5 * time.Second
	refreshBefore = time.Minute
	maxTokenBytes = 64 << 10
)

// NewHTTPClient は、サービス間の通信に使う http.Client を作る。
// 同じ相手への接続を使い回し、つなぎ直す回数を減らす。
func NewHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	return &http.Client{Transport: t}
}

// Options は、tokenURL で取ったトークンを付けて呼ぶ設定を返す。
// ctx に期限がなければ5秒で打ち切る。処理のつながりを追う情報も渡す。
func Options(tokenURL string) (connect.ClientOption, error) {
	trace, err := otelconnect.NewInterceptor(otelconnect.WithoutMetrics())
	if err != nil {
		return nil, fmt.Errorf("client: 追跡の設定: %w", err)
	}
	src := &tokenSource{url: tokenURL}
	return connect.WithInterceptors(trace, connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if _, ok := ctx.Deadline(); !ok {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, callTimeout)
				defer cancel()
			}
			token, err := src.get(ctx, time.Now())
			if err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			req.Header().Set("Authorization", "Bearer "+token)
			res, err := next(ctx, req)
			if connect.CodeOf(err) == connect.CodeUnauthenticated {
				src.forget(token) // 発行元の鍵が変わったとき、次の呼び出しで取り直す
			}
			return res, err
		}
	})), nil
}

// tokenSource は、期限が近づくまで同じトークンを使い回す。
type tokenSource struct {
	url     string
	mu      sync.Mutex
	token   string
	expires time.Time
}

func (s *tokenSource) get(ctx context.Context, now time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && now.Before(s.expires.Add(-refreshBefore)) {
		return s.token, nil
	}
	token, expires, err := fetchToken(ctx, s.url)
	if err != nil {
		return "", err
	}
	s.token, s.expires = token, expires
	return token, nil
}

func (s *tokenSource) forget(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token = ""
	}
}

func fetchToken(ctx context.Context, url string) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("client: トークンの取得: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxTokenBytes))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("client: トークンの取得: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("client: トークンの取得: %s", res.Status)
	}
	token := strings.TrimSpace(string(b))
	expires, err := expiryOf(token)
	return token, expires, err
}

// expiryOf は期限だけを読む。署名は、受け取る側のサービスが確かめる。
func expiryOf(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("client: トークンの形式が正しくありません")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("client: トークンの形式: %w", err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(b, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, errors.New("client: トークンに期限がありません")
	}
	return time.Unix(claims.Exp, 0), nil
}
