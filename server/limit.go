package server

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/time/rate"

	"github.com/tsutsumi389/nakamise-service-kit/authn"
)

// limit は、1人が使える回数。続けて使えるのは1秒に perSecond 回までで、短い間なら burst 回まで使える。
type limit struct {
	perSecond rate.Limit
	burst     int
}

// limits は、種類ごとの上限。画面を普通に使う人と、CSV の取り込みは届かない大きさにする。
//
// サービスは仕事の量が決まらないので限らない。ログインしていない人は、購入画面が全員で1つの番号を使うので、
// ここでは限れない。画面の手前で、接続元ごとに限る。
var limits = map[authn.Kind]limit{
	authn.KindMember: {20, 100},
	authn.KindSeller: {50, 200},
	authn.KindStaff:  {50, 200},
}

const limiterSweep = time.Minute

// limiter は、1台の中で回数を数える。複数台で動かすと、上限は台数の分だけ大きくなる。
type limiter struct {
	limits map[authn.Kind]limit

	mu      sync.Mutex
	callers map[string]*rate.Limiter
	swept   time.Time
}

func newLimiter(limits map[authn.Kind]limit) *limiter {
	return &limiter{limits: limits, callers: map[string]*rate.Limiter{}}
}

func (l *limiter) allow(p authn.Principal, now time.Time) bool {
	lim, ok := l.limits[p.Kind]
	if !ok {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.swept) > limiterSweep {
		for k, c := range l.callers {
			if c.TokensAt(now) >= float64(c.Burst()) { // しばらく使っていない人
				delete(l.callers, k)
			}
		}
		l.swept = now
	}
	key := string(p.Kind) + ":" + p.Subject
	c := l.callers[key]
	if c == nil {
		c = rate.NewLimiter(lim.perSecond, lim.burst)
		l.callers[key] = c
	}
	return c.AllowN(now, 1)
}

func (l *limiter) middleware(next http.Handler) http.Handler {
	ew := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := authn.FromContext(r.Context()); ok && !l.allow(p, time.Now()) {
			_ = ew.Write(w, r, connect.NewError(connect.CodeResourceExhausted, errors.New("操作が多すぎます。少し待ってから、もう一度お試しください")))
			return
		}
		next.ServeHTTP(w, r)
	})
}
