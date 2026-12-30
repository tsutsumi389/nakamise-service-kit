// Package server は、APIの公開と、サービス全体の起動と終了を担う。
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"golang.org/x/sync/errgroup"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
)

const (
	shutdownTimeout = 15 * time.Second
	maxRequestBytes = 4 << 20
	maxHeaderBytes  = 64 << 10
	readTimeout     = 30 * time.Second // 少しずつ送り続けて接続をふさぐ要求を切る
)

// Server は Connect のAPIを公開する。
type Server struct {
	addr  string
	mux   *http.ServeMux
	auth  func(http.Handler) http.Handler
	opts  []connect.HandlerOption
	ready func(context.Context) error
}

// New はサーバーを作る。ready は要求を受けられるかを返す（例: DBへの接続確認）。
func New(addr string, v authn.Verifier, log *slog.Logger, ready func(context.Context) error) (*Server, error) {
	trace, err := otelconnect.NewInterceptor(otelconnect.WithoutMetrics(), otelconnect.WithTrustRemote())
	if err != nil {
		return nil, fmt.Errorf("server: 追跡の設定: %w", err)
	}
	s := &Server{
		addr: addr, mux: http.NewServeMux(), auth: authenticated(v), ready: ready,
		opts: []connect.HandlerOption{
			connect.WithInterceptors(trace, errorInterceptor(log)),
			connect.WithReadMaxBytes(maxRequestBytes),
			connect.WithRecover(func(ctx context.Context, s connect.Spec, _ http.Header, r any) error {
				log.ErrorContext(ctx, "処理が異常終了しました", "procedure", s.Procedure, "panic", r)
				return internalError()
			}),
		},
	}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.ready(ctx); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
		}
	})
	return s, nil
}

// authenticated は、呼び出し元を確かめてから、1人が使う回数を限る。
func authenticated(v authn.Verifier) func(http.Handler) http.Handler {
	auth, limit := authn.Middleware(v), newLimiter(limits).middleware
	return func(next http.Handler) http.Handler { return auth(limit(next)) }
}

// Handle は生成された NewXxxServiceHandler を登録する。登録したAPIはすべてログインが必要になる。
func (s *Server) Handle(build func(opts ...connect.HandlerOption) (string, http.Handler)) {
	s.HandleWith(s.auth, build)
}

// HandleWith は、呼び出し元の確かめ方を auth に置き換えて登録する。
func (s *Server) HandleWith(auth func(http.Handler) http.Handler, build func(opts ...connect.HandlerOption) (string, http.Handler)) {
	path, h := build(s.opts...)
	s.mux.Handle(path, auth(h))
}

// HandleOpen は、呼び出し元を確かめない要求を受ける。公開してよいものだけに使う。
func (s *Server) HandleOpen(pattern string, h http.HandlerFunc) { s.mux.HandleFunc(pattern, h) }

// Handler はテストから直接呼ぶための http.Handler を返す。
func (s *Server) Handler() http.Handler { return s.mux }

// Run は ctx が終わるまで要求を受け、処理中の要求を待ってから終える。
func (s *Server) Run(ctx context.Context) error {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	hs := &http.Server{
		Addr: s.addr, Handler: s.mux, Protocols: &p,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    maxHeaderBytes,
	}
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("server: 待ち受け: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	select {
	case err := <-done:
		return fmt.Errorf("server: %w", err)
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	return hs.Shutdown(sctx)
}

func internalError() error {
	return connect.NewError(connect.CodeInternal, errors.New("内部エラーが発生しました"))
}

// errorInterceptor は、想定外のエラーの中身を記録し、呼び出し元には見せない。
func errorInterceptor(log *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			res, err := next(ctx, req)
			if err == nil {
				return res, nil
			}
			if ce, ok := errors.AsType[*connect.Error](err); ok {
				return nil, ce
			}
			if ctx.Err() != nil {
				return nil, connect.NewError(connect.CodeCanceled, errors.New("要求が中断されました"))
			}
			log.ErrorContext(ctx, "想定外のエラー", "procedure", req.Spec().Procedure, "error", err)
			return nil, internalError()
		}
	}
}

// RunAll は複数の処理を同時に動かす。1つがエラーで終わると、残りも止める。
func RunAll(ctx context.Context, runs ...func(context.Context) error) error {
	g, ctx := errgroup.WithContext(ctx)
	for _, run := range runs {
		g.Go(func() error { return run(ctx) })
	}
	return g.Wait()
}
