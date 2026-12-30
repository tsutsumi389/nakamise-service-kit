package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
)

func TestLimiter(t *testing.T) {
	l, now := newLimiter(map[authn.Kind]limit{authn.KindMember: {perSecond: 1, burst: 3}}), time.Now()
	member := authn.Principal{Kind: authn.KindMember, Subject: "a"}
	count := func(p authn.Principal, at time.Time) (n int) {
		for range 10 {
			if l.allow(p, at) {
				n++
			}
		}
		return n
	}
	if n := count(member, now); n != 3 {
		t.Fatalf("続けて %d 回通りました", n)
	}
	if n := count(authn.Principal{Kind: authn.KindMember, Subject: "b"}, now); n != 3 {
		t.Fatalf("別の人が %d 回しか通りません", n)
	}
	if n := count(authn.Principal{Kind: authn.KindService, Subject: "a"}, now); n != 10 {
		t.Fatalf("サービスが %d 回しか通りません", n)
	}
	if n := count(member, now.Add(2*time.Second)); n != 2 {
		t.Fatalf("2秒後に %d 回通りました", n)
	}
	// 使わなくなった人は覚え続けない。
	l.allow(member, now.Add(time.Hour))
	if len(l.callers) != 1 {
		t.Fatalf("%d 人を覚えています", len(l.callers))
	}
}

func TestLimiterResponse(t *testing.T) {
	h := newLimiter(map[authn.Kind]limit{authn.KindMember: {perSecond: 1, burst: 1}}).middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		r := httptest.NewRequest(http.MethodPost, "/x", nil)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(authn.WithPrincipal(r.Context(), authn.Principal{Kind: authn.KindMember, Subject: "a"})))
		if w.Code != want {
			t.Fatalf("got %d %s, want %d", w.Code, w.Body, want)
		}
	}
}
