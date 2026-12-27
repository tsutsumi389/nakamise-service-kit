package client

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	samplev1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/sample/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/sample/v1/samplev1connect"
)

type upstream struct {
	samplev1connect.UnimplementedReservationServiceHandler
	reject atomic.Bool
	seen   atomic.Value
}

func (u *upstream) GetReservation(_ context.Context, req *connect.Request[samplev1.GetReservationRequest]) (*connect.Response[samplev1.GetReservationResponse], error) {
	u.seen.Store(req.Header().Get("Authorization"))
	if u.reject.Load() {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no"))
	}
	return connect.NewResponse(&samplev1.GetReservationResponse{}), nil
}

func TestTokenIsReusedAndRenewed(t *testing.T) {
	var issued atomic.Int32
	var life atomic.Int64
	life.Store(int64(time.Hour))
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := issued.Add(1)
		claims := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Duration(life.Load())).Unix())
		fmt.Fprintf(w, "h.%s.%d", base64.RawURLEncoding.EncodeToString([]byte(claims)), n)
	}))
	defer auth.Close()
	up := &upstream{}
	mux := http.NewServeMux()
	mux.Handle(samplev1connect.NewReservationServiceHandler(up))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	opts, err := Options(auth.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := samplev1connect.NewReservationServiceClient(NewHTTPClient(), srv.URL, opts)
	call := func() error {
		_, err := c.GetReservation(t.Context(), connect.NewRequest(&samplev1.GetReservationRequest{}))
		return err
	}
	for range 2 {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if issued.Load() != 1 || up.seen.Load() == "" {
		t.Fatalf("取得が %d 回です", issued.Load())
	}
	// 拒否されたら捨て、次に取り直す。
	up.reject.Store(true)
	if err := call(); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal(err)
	}
	up.reject.Store(false)
	life.Store(int64(30 * time.Second)) // 期限の近いトークンは使い回さない
	for range 2 {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if issued.Load() != 3 {
		t.Fatalf("取得が %d 回です", issued.Load())
	}
}

func TestTokenFailureIsUnavailable(t *testing.T) {
	auth := httptest.NewServer(http.NotFoundHandler())
	defer auth.Close()
	opts, err := Options(auth.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := samplev1connect.NewReservationServiceClient(http.DefaultClient, "http://127.0.0.1:1", opts)
	if _, err := c.GetReservation(t.Context(), connect.NewRequest(&samplev1.GetReservationRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal(err)
	}
}
