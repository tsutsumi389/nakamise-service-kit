package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1/identityv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tsutsumi389/nakamise-service-kit/telemetry"
)

// fakeIdentity は、秘密の値とログインの続きを確かめる identity の代わり。
type fakeIdentity struct {
	identityv1connect.UnimplementedLoginServiceHandler
	issued     atomic.Int32
	everywhere atomic.Bool
	loggedOut  atomic.Bool
	denied     atomic.Bool
	oneFactor  atomic.Bool // 最初のログインでは、二段階認証が済んでいないことにする
}

func (f *fakeIdentity) StartLogin(_ context.Context, r *connect.Request[identityv1.StartLoginRequest]) (*connect.Response[identityv1.StartLoginResponse], error) {
	if name, secret, ok := (&http.Request{Header: r.Header()}).BasicAuth(); !ok || name != "portal" || secret != "s3cret" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("秘密の値が違います"))
	}
	u := "https://login.test/authorize"
	if r.Msg.GetRegister() {
		u += "?prompt=create"
	}
	return connect.NewResponse(&identityv1.StartLoginResponse{AuthorizationUrl: u, LoginToken: "login-1"}), nil
}

func (f *fakeIdentity) CompleteLogin(_ context.Context, r *connect.Request[identityv1.CompleteLoginRequest]) (*connect.Response[identityv1.CompleteLoginResponse], error) {
	if f.denied.Load() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("登録がありません"))
	}
	if f.oneFactor.Swap(false) {
		return connect.NewResponse(&identityv1.CompleteLoginResponse{
			SecondFactor: &identityv1.StartLoginResponse{AuthorizationUrl: "https://login.test/mfa", LoginToken: "login-1"},
		}), nil
	}
	if r.Msg.GetLoginToken() != "login-1" || r.Msg.GetCode() != "code" || r.Msg.GetState() != "state" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("やり直してください"))
	}
	return connect.NewResponse(&identityv1.CompleteLoginResponse{SessionToken: "session-1"}), nil
}

func (f *fakeIdentity) IssueToken(_ context.Context, r *connect.Request[identityv1.IssueTokenRequest]) (*connect.Response[identityv1.IssueTokenResponse], error) {
	if r.Msg.GetSessionToken() != "session-1" || f.loggedOut.Load() {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("切れました"))
	}
	f.issued.Add(1)
	return connect.NewResponse(&identityv1.IssueTokenResponse{
		AccessToken: &identityv1.AccessToken{Value: "access-1", ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute))},
		Viewer:      &identityv1.Viewer{AccountId: "a1", Name: "見本 花子", ShopIds: []string{"shop-a"}},
	}), nil
}

func (f *fakeIdentity) Logout(_ context.Context, r *connect.Request[identityv1.LogoutRequest]) (*connect.Response[identityv1.LogoutResponse], error) {
	if f.loggedOut.Load() && r.Msg.GetEverywhere() {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("切れています"))
	}
	f.loggedOut.Store(true)
	f.everywhere.Store(r.Msg.GetEverywhere())
	return connect.NewResponse(&identityv1.LogoutResponse{LogoutUrl: "https://login.test/end"}), nil
}

type env struct {
	t        *testing.T
	identity *fakeIdentity
	url      string
	client   *http.Client
}

func start(t *testing.T) env {
	t.Helper()
	identity := &fakeIdentity{}
	mux := http.NewServeMux()
	mux.Handle(identityv1connect.NewLoginServiceHandler(identity))
	is := httptest.NewServer(mux)
	t.Cleanup(is.Close)
	// 届いた内容をそのまま返すAPIの入口。
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "leak=1")
		if r.URL.Path == "/x/Unauthorized" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path, "auth": r.Header.Get("Authorization"), "cookie": r.Header.Get("Cookie"), "body": string(b)})
	}))
	t.Cleanup(api.Close)
	h, err := New(Config{
		Name: "portal", Secret: "s3cret", PublicURL: "http://portal.test", IdentityURL: is.URL, APIURL: api.URL, ImageSources: "https:",
		Log:   telemetry.NewLogger(t.Output(), "portal"),
		Files: fstest.MapFS{"index.html": {Data: []byte("画面")}, "assets/a.js": {Data: []byte("js")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	return env{t, identity, ts.URL, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (e env) do(method, path, body string, header ...string) (*http.Response, string) {
	e.t.Helper()
	r, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	r.Host = "portal.test"
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := e.client.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return res, string(b)
}

func (e env) login(next string) *http.Response {
	e.t.Helper()
	if res, _ := e.do("GET", "/login?next="+url.QueryEscape(next), ""); res.Header.Get("Location") != "https://login.test/authorize" {
		e.t.Fatalf("got %v", res.Header)
	}
	res, _ := e.do("GET", "/login/callback?code=code&state=state", "")
	return res
}

func TestLoginThenCallAPI(t *testing.T) {
	e := start(t)
	if res, _ := e.do("GET", "/me", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ログイン前に %d", res.StatusCode)
	}
	if res, _ := e.do("POST", "/api/x/Y", "{}"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ログイン前のAPIが %d", res.StatusCode)
	}
	res := e.login("/orders?status=1")
	if res.Header.Get("Location") != "/orders?status=1" {
		t.Fatalf("戻り先が %s", res.Header.Get("Location"))
	}
	for _, c := range res.Cookies() {
		if c.MaxAge > 0 && (!c.HttpOnly || c.SameSite != http.SameSiteLaxMode) {
			t.Fatalf("Cookie の守りが足りません: %v", c)
		}
	}
	if _, body := e.do("GET", "/me", ""); !strings.Contains(body, `"shopIds":["shop-a"]`) || !strings.Contains(body, `"roles":[]`) || strings.Contains(body, "access-1") {
		t.Fatalf("got %s", body)
	}
	res, body := e.do("POST", "/api/nakamise.x.v1.X/Get", `{"a":1}`, "Authorization", "Bearer 偽物")
	want := `{"auth":"Bearer access-1","body":"{\"a\":1}","cookie":"","path":"/nakamise.x.v1.X/Get"}`
	if strings.TrimSpace(body) != want || res.Header.Get("Set-Cookie") != "" {
		t.Fatalf("got %s %v", body, res.Header)
	}
	if n := e.identity.issued.Load(); n != 1 {
		t.Fatalf("トークンを %d 回取りました", n)
	}
	// 断られたトークンと、取り直しを求められたトークンは捨てる。
	e.do("POST", "/api/x/Unauthorized", "{}")
	e.do("GET", "/me", "")
	e.do("GET", "/me?fresh=1", "")
	if n := e.identity.issued.Load(); n != 3 {
		t.Fatalf("トークンを %d 回取りました", n)
	}

	if res, _ := e.do("POST", "/logout", "", "Sec-Fetch-Site", "cross-site"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("他のサイトからのログアウトが %d", res.StatusCode)
	}
	if res, _ := e.do("POST", "/api/x/Y", "{}", "Sec-Fetch-Site", "cross-site"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("他のサイトからのAPIが %d", res.StatusCode)
	}
	if _, body := e.do("POST", "/logout", ""); !strings.Contains(body, "https://login.test/end") {
		t.Fatalf("got %s", body)
	}
	if res, _ := e.do("GET", "/me", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ログアウト後に %d", res.StatusCode)
	}
}

func TestLogoutEverywhere(t *testing.T) {
	e := start(t)
	e.login("/")
	if res, body := e.do("POST", "/logout?everywhere=1", ""); res.StatusCode != http.StatusOK || !strings.Contains(body, "https://login.test/end") || !e.identity.everywhere.Load() {
		t.Fatalf("got %d %s", res.StatusCode, body)
	}
}

// 先にログインが切れていたら、ほかの端末は終わらせていないので、済んだことにしない。
func TestLogoutEverywhereAfterExpiry(t *testing.T) {
	e := start(t)
	e.login("/")
	e.identity.loggedOut.Store(true)
	if res, _ := e.do("POST", "/logout?everywhere=1", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got %d", res.StatusCode)
	}
}

func TestLoginFailures(t *testing.T) {
	e := start(t)
	if res, _ := e.do("GET", "/login/callback?code=code&state=state", ""); res.Header.Get("Location") != "/?login_error=expired" {
		t.Fatalf("始めていないログインが %v", res.Header)
	}
	e.do("GET", "/login", "")
	if res, _ := e.do("GET", "/login/callback?code=code&state=other", ""); res.Header.Get("Location") != "/?login_error=expired" {
		t.Fatalf("違う state が %v", res.Header)
	}
	e.identity.denied.Store(true)
	if res := e.login("/"); res.Header.Get("Location") != "/?login_error=denied" {
		t.Fatalf("got %v", res.Header)
	}
	if res, _ := e.do("GET", "/me", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("断られた後に %d", res.StatusCode)
	}
}

// 二段階認証が済むまではログインにせず、済んだら最初に開こうとした場所へ進む。
func TestSecondFactor(t *testing.T) {
	e := start(t)
	e.identity.oneFactor.Store(true)
	if res := e.login("/orders?a=b"); res.Header.Get("Location") != "https://login.test/mfa" {
		t.Fatalf("got %v", res.Header)
	}
	if res, _ := e.do("GET", "/me", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("二段階認証の前に %d", res.StatusCode)
	}
	if res, _ := e.do("GET", "/login/callback?code=code&state=state", ""); res.Header.Get("Location") != "/orders?a=b" {
		t.Fatalf("got %v", res.Header)
	}
	if res, _ := e.do("GET", "/me", ""); res.StatusCode != http.StatusOK {
		t.Fatalf("二段階認証の後に %d", res.StatusCode)
	}
}

func TestHTTPSOnly(t *testing.T) {
	for public, want := range map[string]bool{"https://portal.test": true, "http://portal.test": false} {
		h, err := New(Config{Name: "portal", PublicURL: public, Files: fstest.MapFS{"index.html": {}}})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if got := w.Header().Get("Strict-Transport-Security") != ""; got != want {
			t.Errorf("%s: got %v", public, w.Header())
		}
	}
}

func TestLoginMovesToPublicURL(t *testing.T) {
	e := start(t)
	get := func(path string) string {
		res, err := e.client.Get(e.url + path) // Host は 127.0.0.1 のまま
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.Header.Get("Location")
	}
	if got := get("/login?next=/a"); got != "http://portal.test/login?moved=1&next=%2Fa" {
		t.Fatalf("got %s", got)
	}
	// 途中の仕組みが Host を書き換えるときも、行き来し続けない。
	if got := get("/login?next=/a&moved=1"); got != "https://login.test/authorize" {
		t.Fatalf("got %s", got)
	}
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/a?b=c": "/a?b=c", "": "/", "a": "/", "//evil.test": "/", "https://evil.test/": "/", "/\\evil.test": "/", "javascript:alert(1)": "/", "/a\nb": "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestStatic(t *testing.T) {
	e := start(t)
	for _, c := range []struct {
		path, body, cache string
		status            int
	}{
		{"/", "画面", "no-cache", 200},
		{"/products/1", "画面", "no-cache", 200},
		{"/index.html", "画面", "no-cache", 200},
		{"/assets/a.js", "js", "public, max-age=31536000, immutable", 200},
		{"/assets/none.js", "404 page not found\n", "", 404},
	} {
		res, body := e.do("GET", c.path, "")
		if res.StatusCode != c.status || body != c.body || res.Header.Get("Cache-Control") != c.cache {
			t.Errorf("%s: got %d %q %q", c.path, res.StatusCode, body, res.Header.Get("Cache-Control"))
		}
		if !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: CSP がありません", c.path)
		}
	}
}
