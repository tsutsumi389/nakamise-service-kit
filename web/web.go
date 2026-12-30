// Package web は、ブラウザーで動く画面を配り、ログインを保つ小さなサーバーを動かす。
//
// トークンはブラウザーに渡さない。ブラウザーには、スクリプトから読めない Cookie だけを持たせ、
// 画面からのAPIの要求には、このサーバーがトークンを付けて入口へ渡す。
package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1/identityv1connect"

	"github.com/tsutsumi389/nakamise-service-kit/client"
	"github.com/tsutsumi389/nakamise-service-kit/config"
	"github.com/tsutsumi389/nakamise-service-kit/telemetry"
)

const (
	loginMaxAge   = 10 * 60
	sessionMaxAge = 30 * 24 * 60 * 60 // 実際の期限は identity が決める
	maxBodyBytes  = 4 << 20
	maxHeadBytes  = 64 << 10
	readLimit     = 30 * time.Second
	upstreamLimit = 15 * time.Second
	shutdownLimit = 15 * time.Second
)

// Config は画面のサーバーの設定。
type Config struct {
	Name         string // identity に登録した画面の名前
	Secret       string // identity に登録した秘密の値
	PublicURL    string // ブラウザーで開くURL。例: https://seller.example.com
	IdentityURL  string
	APIURL       string // APIの入口
	Files        fs.FS  // 画面のファイル。index.html を含む
	Log          *slog.Logger
	ImageSources string // 画像を読み込んでよい場所。CSP の img-src に加える
}

// Main は環境変数から設定を読み、終了の合図まで動かす。
//
// 使う環境変数: PUBLIC_URL、IDENTITY_URL、API_URL、CLIENT_SECRET（以上は必須）、
// PORT（既定は 8080）、WEB_DIR（既定は /web）、IMAGE_SOURCES（既定は https:）。
func Main(name string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, name); err != nil {
		slog.Error("画面のサーバーを終了します", "service", name, "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, name string) error {
	env := map[string]string{}
	for _, key := range []string{"PUBLIC_URL", "IDENTITY_URL", "API_URL", "CLIENT_SECRET"} {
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
	h, err := New(Config{
		Name: name, Secret: env["CLIENT_SECRET"], PublicURL: env["PUBLIC_URL"], IdentityURL: env["IDENTITY_URL"], APIURL: env["API_URL"],
		Files: os.DirFS(config.Get("WEB_DIR", "/web")), Log: log, ImageSources: config.Get("IMAGE_SOURCES", "https:"),
	})
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: readLimit, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: maxHeadBytes}
	ln, err := net.Listen("tcp", ":"+config.Get("PORT", "8080"))
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	log.InfoContext(ctx, "画面のサーバーを開始しました")
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownLimit)
	defer cancel()
	return srv.Shutdown(sctx)
}

type handler struct {
	Config
	login  identityv1connect.LoginServiceClient
	tokens *tokenCache
	host   string
	secure bool
}

// New は画面のサーバーを作る。
//
//	GET  /login           ログインを始める。next に戻り先、register=1 で登録の画面
//	GET  /login/callback  ログイン画面からの戻り先
//	POST /logout          ログアウトし、次に開くURLを返す。everywhere=1 で、すべての端末のログインを終わらせる
//	GET  /me              ログインしている人。fresh=1 で店舗と役割を取り直す
//	POST /api/            APIの入口へ渡す
//	GET  /                画面のファイル
func New(c Config) (http.Handler, error) {
	api, err := url.Parse(c.APIURL)
	if err != nil {
		return nil, err
	}
	public, err := url.Parse(c.PublicURL)
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(c.Files, "index.html")
	if err != nil {
		return nil, err
	}
	login := identityv1connect.NewLoginServiceClient(client.NewHTTPClient(), c.IdentityURL, connect.WithInterceptors(basicAuth(c.Name, c.Secret)))
	h := &handler{Config: c, login: login, host: public.Host, secure: public.Scheme == "https"}
	h.tokens = newTokenCache(func(ctx context.Context, session string) (*identityv1.IssueTokenResponse, error) {
		res, err := login.IssueToken(ctx, connect.NewRequest(&identityv1.IssueTokenRequest{SessionToken: session}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /login", h.start)
	mux.HandleFunc("GET /login/callback", h.callback)
	mux.HandleFunc("POST /logout", h.logout)
	mux.HandleFunc("GET /me", h.me)
	mux.Handle("POST /api/", h.proxy(api))
	mux.Handle("GET /", static(c.Files, index))
	// 他のサイトの画面から、ログイン中の利用者として操作されるのを防ぐ。
	return headers(c.ImageSources, h.secure, http.NewCrossOriginProtection().Handler(mux)), nil
}

func basicAuth(name, secret string) connect.UnaryInterceptorFunc {
	r := http.Request{Header: http.Header{}}
	r.SetBasicAuth(name, secret)
	value := r.Header.Get("Authorization")
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx, cancel := context.WithTimeout(ctx, upstreamLimit)
			defer cancel()
			req.Header().Set("Authorization", value)
			return next(ctx, req)
		}
	}
}

func (h *handler) cookie(name string) string {
	if h.secure {
		return "__Host-" + h.Name + "-" + name
	}
	return h.Name + "-" + name
}

func (h *handler) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: h.cookie(name), Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h *handler) readCookie(r *http.Request, name string) string {
	c, err := r.Cookie(h.cookie(name))
	if err != nil {
		return ""
	}
	return c.Value
}

// localPath は、同じ画面の中の戻り先だけを通す。それ以外は最初の画面にする。
func localPath(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	return next
}

func (h *handler) start(w http.ResponseWriter, r *http.Request) {
	// ログイン画面からは PublicURL に戻る。別の名前で開いていると Cookie が届かないので、先に移る。
	if q := r.URL.Query(); r.Host != h.host && !q.Has("moved") {
		q.Set("moved", "1")
		http.Redirect(w, r, h.PublicURL+"/login?"+q.Encode(), http.StatusFound)
		return
	}
	res, err := h.login.StartLogin(r.Context(), connect.NewRequest(&identityv1.StartLoginRequest{Register: r.URL.Query().Get("register") == "1"}))
	if err != nil {
		h.Log.ErrorContext(r.Context(), "ログインを始められませんでした", "error", err)
		h.fail(w, r, "unavailable")
		return
	}
	h.toLogin(w, r, res.Msg, url.QueryEscape(localPath(r.URL.Query().Get("next"))))
}

// toLogin は、利用者をログイン画面へ移す。next は、ログインの後に開く場所をエスケープしたもの。
func (h *handler) toLogin(w http.ResponseWriter, r *http.Request, to *identityv1.StartLoginResponse, next string) {
	h.setCookie(w, "login", to.GetLoginToken()+"."+next, loginMaxAge)
	http.Redirect(w, r, to.GetAuthorizationUrl(), http.StatusFound)
}

func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	token, next, _ := strings.Cut(h.readCookie(r, "login"), ".")
	h.setCookie(w, "login", "", -1)
	q := r.URL.Query()
	if token == "" || q.Get("code") == "" {
		h.fail(w, r, "expired")
		return
	}
	res, err := h.login.CompleteLogin(r.Context(), connect.NewRequest(&identityv1.CompleteLoginRequest{
		LoginToken: token, Code: q.Get("code"), State: q.Get("state"),
	}))
	if err != nil {
		reason := "unavailable"
		switch connect.CodeOf(err) {
		case connect.CodePermissionDenied:
			reason = "denied"
		case connect.CodeUnauthenticated, connect.CodeInvalidArgument:
			reason = "expired"
		default:
			h.Log.ErrorContext(r.Context(), "ログインを終えられませんでした", "error", err)
		}
		h.fail(w, r, reason)
		return
	}
	if again := res.Msg.GetSecondFactor(); again != nil {
		h.toLogin(w, r, again, next) // 二段階認証を設定してもらい、もう一度ここへ戻る
		return
	}
	h.setCookie(w, "session", res.Msg.GetSessionToken(), sessionMaxAge)
	if next, err = url.QueryUnescape(next); err != nil {
		next = "/"
	}
	http.Redirect(w, r, localPath(next), http.StatusFound)
}

// fail は、理由を付けて最初の画面へ戻す。説明の文は画面が出す。
func (h *handler) fail(w http.ResponseWriter, r *http.Request, reason string) {
	http.Redirect(w, r, "/?login_error="+reason, http.StatusFound)
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	next := "/"
	if session := h.readCookie(r, "session"); session != "" {
		res, err := h.login.Logout(r.Context(), connect.NewRequest(&identityv1.LogoutRequest{
			SessionToken: session, Everywhere: r.URL.Query().Get("everywhere") == "1",
		}))
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			// 先に切れていた。ほかの端末は終わらせていないので、済んだことにはしない。
			h.tokens.forget(session)
			h.setCookie(w, "session", "", -1)
			writeError(w, http.StatusUnauthorized, connect.CodeUnauthenticated, "ログインが必要です")
			return
		}
		if err != nil {
			h.Log.ErrorContext(r.Context(), "ログアウトできませんでした", "error", err)
			http.Error(w, "ログアウトできませんでした", http.StatusBadGateway)
			return
		}
		h.tokens.forget(session)
		next = res.Msg.GetLogoutUrl()
	}
	h.setCookie(w, "session", "", -1)
	writeJSON(w, map[string]string{"url": next})
}

func (h *handler) me(w http.ResponseWriter, r *http.Request) {
	session := h.readCookie(r, "session")
	if r.URL.Query().Get("fresh") == "1" {
		h.tokens.forget(session)
	}
	issued, ok := h.token(w, r, session)
	if !ok {
		return
	}
	v := issued.GetViewer()
	writeJSON(w, map[string]any{
		"accountId": v.GetAccountId(), "name": v.GetName(), "email": v.GetEmail(),
		"shopIds": append([]string{}, v.GetShopIds()...), "roles": append([]string{}, v.GetRoles()...),
	})
}

// token は、ログイン中ならトークンを返す。そうでなければ応答を書いて false を返す。
func (h *handler) token(w http.ResponseWriter, r *http.Request, session string) (*identityv1.IssueTokenResponse, bool) {
	if session == "" {
		writeError(w, http.StatusUnauthorized, connect.CodeUnauthenticated, "ログインが必要です")
		return nil, false
	}
	issued, err := h.tokens.get(r.Context(), session, time.Now())
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		h.setCookie(w, "session", "", -1)
		writeError(w, http.StatusUnauthorized, connect.CodeUnauthenticated, "ログインが必要です")
		return nil, false
	}
	if err != nil {
		h.Log.ErrorContext(r.Context(), "トークンを取得できませんでした", "error", err)
		writeError(w, http.StatusServiceUnavailable, connect.CodeUnavailable, "いまは利用できません")
		return nil, false
	}
	return issued, true
}

func (h *handler) proxy(api *url.URL) http.Handler {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	p := &httputil.ReverseProxy{
		Transport: t,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(api)
			r.Out.URL.Path = path.Clean(strings.TrimPrefix(r.In.URL.Path, "/api"))
			r.Out.URL.RawPath = ""
			r.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				h.Log.ErrorContext(r.Context(), "APIに渡せませんでした", "error", err)
			}
			writeError(w, http.StatusServiceUnavailable, connect.CodeUnavailable, "いまは利用できません")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session := h.readCookie(r, "session")
		issued, ok := h.token(w, r, session)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), upstreamLimit)
		defer cancel()
		r = r.WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+issued.GetAccessToken().GetValue())
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		rec := &statusRecorder{ResponseWriter: w}
		p.ServeHTTP(rec, r)
		if rec.status == http.StatusUnauthorized {
			h.tokens.forget(session) // 署名の鍵が変わったとき、次の要求で取り直す
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// static は画面のファイルを返す。ファイルがなければ index.html を返し、画面の側で行き先を決める。
func static(files fs.FS, index []byte) http.Handler {
	server := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if info, err := fs.Stat(files, name); err == nil && !info.IsDir() && name != "index.html" {
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			server.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}

func headers(images string, secure bool, next http.Handler) http.Handler {
	csp := "default-src 'self'; img-src 'self' data: " + images + "; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Permissions-Policy", "camera=(), geolocation=(), microphone=(), payment=(), usb=()")
		if secure { // 2回目からは、ブラウザーが必ず https でつなぐ
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// writeError は、APIのエラーと同じ形で返す。
func writeError(w http.ResponseWriter, status int, code connect.Code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code.String(), "message": message})
}
