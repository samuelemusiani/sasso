package api

import (
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	loginWindow       = 15 * time.Minute
	loginUserLimit    = 10
	loginAccountLimit = 100
	loginIPLimit      = 50
)

type loginAccountKey struct {
	realm    uint
	username string
}

type loginUserKey struct {
	account loginAccountKey
	ip      netip.Prefix
}

func newLoginUserKey(realm uint, username string, ip netip.Prefix) loginUserKey {
	return loginUserKey{account: loginAccountKey{realm: realm, username: strings.ToLower(username)}, ip: ip}
}

type loginAttempts struct {
	n   int
	end time.Time
}

// loginLimiter counts login attempts per user and client address
// (loginUserKey), per user (loginAccountKey) and per client address
// (netip.Prefix) in fixed windows
type loginLimiter struct {
	mu       sync.Mutex
	attempts map[any]*loginAttempts
	pruned   time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{mu: sync.Mutex{}, attempts: map[any]*loginAttempts{}, pruned: time.Time{}}
}

// reserve takes one attempt on the user, account and ip keys and returns 0,
// or, if any key is at its limit, takes nothing and returns the time until
// its window ends
func (l *loginLimiter) reserve(user loginUserKey, ip netip.Prefix) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()

	if now.Sub(l.pruned) >= time.Minute {
		for k, a := range l.attempts {
			if !now.Before(a.end) {
				delete(l.attempts, k)
			}
		}

		l.pruned = now
	}

	keys := []struct {
		key   any
		limit int
	}{{user, loginUserLimit}, {user.account, loginAccountLimit}, {ip, loginIPLimit}}

	for _, k := range keys {
		if a := l.attempts[k.key]; a != nil && now.Before(a.end) && a.n >= k.limit {
			return a.end.Sub(now)
		}
	}

	for _, k := range keys {
		a := l.attempts[k.key]
		if a == nil || !now.Before(a.end) {
			a = &loginAttempts{n: 0, end: now.Add(loginWindow)}
			l.attempts[k.key] = a
		}

		a.n++
	}

	return 0
}

// release gives back one attempt taken by reserve on each key
func (l *loginLimiter) release(keys ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, k := range keys {
		if a := l.attempts[k]; a != nil && a.n > 0 {
			a.n--
		}
	}
}

func (l *loginLimiter) forget(key any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.attempts, key)
}
