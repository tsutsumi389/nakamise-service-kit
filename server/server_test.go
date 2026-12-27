package server_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	samplev1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/sample/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/sample/v1/samplev1connect"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
	"github.com/tsutsumi389/nakamise-service-kit/server"
	"github.com/tsutsumi389/nakamise-service-kit/telemetry"
)

type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, token string) (authn.Principal, error) {
	if token != "ok" {
		return authn.Principal{}, errors.New("bad token")
	}
	return authn.Principal{Subject: "u1", Kind: authn.KindStaff}, nil
}

type activities struct {
	samplev1connect.UnimplementedActivityServiceHandler
}

func (activities) ListActivities(_ context.Context, r *connect.Request[samplev1.ListActivitiesRequest]) (*connect.Response[samplev1.ListActivitiesResponse], error) {
	switch r.Msg.GetShopId() {
	case "error":
		return nil, errors.New("秘密の接続先 db:5432")
	case "panic":
		panic("秘密の値")
	}
	return connect.NewResponse(&samplev1.ListActivitiesResponse{}), nil
}

func newServer(t *testing.T, addr string, ready error) (*server.Server, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	s, err := server.New(addr, fakeVerifier{}, telemetry.NewLogger(&buf, "test"), func(context.Context) error { return ready })
	if err != nil {
		t.Fatal(err)
	}
	s.Handle(func(o ...connect.HandlerOption) (string, http.Handler) {
		return samplev1connect.NewActivityServiceHandler(activities{}, o...)
	})
	return s, &buf
}

func TestErrors(t *testing.T) {
	s, logs := newServer(t, "", nil)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	client := samplev1connect.NewActivityServiceClient(ts.Client(), ts.URL)
	for _, c := range []struct {
		token, shop string
		want        connect.Code
	}{{"ok", "a", 0}, {"", "a", connect.CodeUnauthenticated}, {"ok", "error", connect.CodeInternal}, {"ok", "panic", connect.CodeInternal}} {
		req := connect.NewRequest(&samplev1.ListActivitiesRequest{ShopId: c.shop})
		if c.token != "" {
			req.Header().Set("Authorization", "Bearer "+c.token)
		}
		_, err := client.ListActivities(t.Context(), req)
		if c.want == 0 && err != nil || c.want != 0 && connect.CodeOf(err) != c.want {
			t.Errorf("%+v: got %v", c, err)
		}
		if err != nil && strings.Contains(err.Error(), "秘密") {
			t.Errorf("内部の情報が漏れています: %v", err)
		}
	}
	if n := strings.Count(logs.String(), "秘密"); n != 2 {
		t.Errorf("ログに残るはずのエラーが %d 件です: %s", n, logs)
	}
}

func TestReady(t *testing.T) {
	for want, err := range map[int]error{200: nil, 503: errors.New("db down")} {
		s, _ := newServer(t, "", err)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != want {
			t.Errorf("got %d, want %d", w.Code, want)
		}
	}
}

func TestRunStopsGracefully(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s, _ := newServer(t, addr, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.RunAll(ctx, s.Run) }()
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
			res.Body.Close()
			break
		} else if i > 100 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
