package web

import (
	"context"
	"sync"
	"time"

	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
)

const (
	refreshBefore = 30 * time.Second
	sweepEvery    = time.Minute
)

// tokenCache は、ログインごとのトークンを期限が近づくまで使い回す。
type tokenCache struct {
	issue func(context.Context, string) (*identityv1.IssueTokenResponse, error)

	mu      sync.Mutex
	entries map[string]*tokenEntry
	swept   time.Time
}

type tokenEntry struct {
	mu     sync.Mutex // 同じログインの取得を1回にまとめる
	issued *identityv1.IssueTokenResponse
	// 使い終わったものを片づける時刻。tokenCache.mu で守る。
	expires time.Time
}

func newTokenCache(issue func(context.Context, string) (*identityv1.IssueTokenResponse, error)) *tokenCache {
	return &tokenCache{issue: issue, entries: map[string]*tokenEntry{}}
}

func (c *tokenCache) get(ctx context.Context, session string, now time.Time) (*identityv1.IssueTokenResponse, error) {
	e := c.entry(session, now)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.issued != nil && now.Before(e.issued.GetAccessToken().GetExpiresAt().AsTime().Add(-refreshBefore)) {
		return e.issued, nil
	}
	issued, err := c.issue(ctx, session)
	if err != nil {
		c.forget(session)
		return nil, err
	}
	e.issued = issued
	c.mu.Lock()
	e.expires = issued.GetAccessToken().GetExpiresAt().AsTime()
	c.mu.Unlock()
	return issued, nil
}

func (c *tokenCache) entry(session string, now time.Time) *tokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.swept) > sweepEvery {
		for k, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		}
		c.swept = now
	}
	e := c.entries[session]
	if e == nil {
		e = &tokenEntry{expires: now.Add(sweepEvery)}
		c.entries[session] = e
	}
	return e
}

func (c *tokenCache) forget(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, session)
}
