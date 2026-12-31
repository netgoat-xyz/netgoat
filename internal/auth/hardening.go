package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	csrfCookieName = "netgoat_csrf"
	csrfFormField  = "csrf_token"
	csrfHeaderName = "X-CSRF-Token"
	csrfTTL        = 10 * time.Minute
)

var cookieSecureMode atomic.Value

func init() {
	cookieSecureMode.Store("auto")
}

// ConfigureCookieSecure sets the authentication cookie Secure policy. Valid
// values are "auto", "always", and "never".
func ConfigureCookieSecure(mode string) error {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	switch normalized {
	case "", "auto":
		normalized = "auto"
	case "always", "never":
	default:
		return fmt.Errorf("auth.cookie_secure must be auto, always, or never")
	}
	cookieSecureMode.Store(normalized)
	return nil
}

// SecureCookieRequest reports whether authentication cookies should carry the
// Secure attribute. Auto mode treats a trusted front proxy's HTTPS signal as
// secure; spoofing that header can only make the cookie stricter.
func SecureCookieRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	mode, _ := cookieSecureMode.Load().(string)
	switch mode {
	case "always":
		return true
	case "never":
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

func loginClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(strings.TrimSpace(r.RemoteAddr), "[]")
}

func sessionTokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newCSRFToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func setCSRFCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    token,
		Path:     "/login",
		MaxAge:   int(csrfTTL.Seconds()),
		Expires:  time.Now().Add(csrfTTL).UTC(),
		Secure:   SecureCookieRequest(r),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func clearCSRFCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    "",
		Path:     "/login",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		Secure:   SecureCookieRequest(r),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func csrfTokenMatches(r *http.Request, submitted string) bool {
	if r == nil || submitted == "" {
		return false
	}
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(submitted)) == 1
}

func authCookie(r *http.Request, token string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     "auth_token",
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		Expires:  time.Now().Add(time.Duration(maxAge) * time.Second).UTC(),
		Secure:   SecureCookieRequest(r),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}

func clearAuthCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "auth_token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		Secure:   SecureCookieRequest(r),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// LoginGuard bounds password attempts per client address and per account. It
// is intentionally in-memory and bounded: losing state on restart is
// preferable to an unbounded attacker-controlled map.
type LoginGuard struct {
	mu sync.Mutex

	now        func() time.Time
	ipWindow   map[string]*attemptWindow
	account    map[string]*attemptWindow
	maxEntries int

	ipLimit           int
	ipPeriod          time.Duration
	accountFailures   int
	accountLockBase   time.Duration
	accountLockMax    time.Duration
	accountResetAfter time.Duration
}

type attemptWindow struct {
	start        time.Time
	count        int
	failures     int
	blockedUntil time.Time
	lastSeen     time.Time
}

// NewLoginGuard returns a guard with production defaults: 60 attempts per five
// minutes per client address, and exponential account backoff after five
// failures (30 seconds, doubling to 15 minutes).
func NewLoginGuard() *LoginGuard {
	return &LoginGuard{
		now:               time.Now,
		ipWindow:          make(map[string]*attemptWindow),
		account:           make(map[string]*attemptWindow),
		maxEntries:        10000,
		ipLimit:           60,
		ipPeriod:          5 * time.Minute,
		accountFailures:   5,
		accountLockBase:   30 * time.Second,
		accountLockMax:    15 * time.Minute,
		accountResetAfter: 30 * time.Minute,
	}
}

// Allow reports whether a login attempt may proceed and, when blocked, how long
// the caller should wait.
func (g *LoginGuard) Allow(ip, username string) (bool, time.Duration) {
	if g == nil {
		return true, 0
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(now)

	ipKey := strings.TrimSpace(ip)
	if ipKey == "" {
		ipKey = "unknown"
	}
	ipEntry := g.ipWindow[ipKey]
	if ipEntry == nil || now.Sub(ipEntry.start) >= g.ipPeriod {
		ipEntry = &attemptWindow{start: now}
		g.ipWindow[ipKey] = ipEntry
	}
	ipEntry.lastSeen = now
	if ipEntry.count >= g.ipLimit {
		remaining := g.ipPeriod - now.Sub(ipEntry.start)
		if remaining < time.Second {
			remaining = time.Second
		}
		return false, remaining
	}
	ipEntry.count++

	accountKey := strings.ToLower(strings.TrimSpace(username))
	if accountKey == "" {
		accountKey = "unknown"
	}
	accountEntry := g.account[accountKey]
	if accountEntry != nil {
		accountEntry.lastSeen = now
		if now.Before(accountEntry.blockedUntil) {
			return false, accountEntry.blockedUntil.Sub(now)
		}
		if g.accountResetAfter > 0 && now.Sub(accountEntry.start) >= g.accountResetAfter {
			delete(g.account, accountKey)
		}
	}
	return true, 0
}

// RecordFailure records a failed credential check for the account.
func (g *LoginGuard) RecordFailure(ip, username string) {
	if g == nil {
		return
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(now)

	accountKey := strings.ToLower(strings.TrimSpace(username))
	if accountKey == "" {
		accountKey = "unknown"
	}
	entry := g.account[accountKey]
	if entry == nil {
		entry = &attemptWindow{start: now}
		g.account[accountKey] = entry
	}
	entry.lastSeen = now
	entry.failures++
	if entry.failures >= g.accountFailures {
		exponent := entry.failures - g.accountFailures
		if exponent > 5 {
			exponent = 5
		}
		lock := g.accountLockBase * time.Duration(1<<uint(exponent))
		if lock > g.accountLockMax {
			lock = g.accountLockMax
		}
		entry.blockedUntil = now.Add(lock)
	}
}

// Reset clears the account failure state after a successful login.
func (g *LoginGuard) Reset(ip, username string) {
	if g == nil {
		return
	}
	accountKey := strings.ToLower(strings.TrimSpace(username))
	if accountKey == "" {
		accountKey = "unknown"
	}
	g.mu.Lock()
	delete(g.account, accountKey)
	g.mu.Unlock()
}

func (g *LoginGuard) pruneLocked(now time.Time) {
	if len(g.ipWindow)+len(g.account) < g.maxEntries {
		return
	}
	cutoff := now.Add(-g.accountResetAfter)
	for key, entry := range g.ipWindow {
		if entry.lastSeen.Before(cutoff) {
			delete(g.ipWindow, key)
		}
	}
	for key, entry := range g.account {
		if entry.lastSeen.Before(cutoff) && !now.Before(entry.blockedUntil) {
			delete(g.account, key)
		}
	}
	if len(g.ipWindow)+len(g.account) < g.maxEntries {
		return
	}
	// Still over the bound: drop the oldest entries. This can shorten a
	// lockout, but it keeps memory attacker-bounded.
	for len(g.ipWindow)+len(g.account) >= g.maxEntries {
		var oldestKey string
		var oldest time.Time
		for key, entry := range g.ipWindow {
			if oldestKey == "" || entry.lastSeen.Before(oldest) {
				oldestKey, oldest = key, entry.lastSeen
			}
		}
		for key, entry := range g.account {
			if oldestKey == "" || entry.lastSeen.Before(oldest) {
				oldestKey, oldest = "acct:"+key, entry.lastSeen
			}
		}
		if oldestKey == "" {
			return
		}
		if strings.HasPrefix(oldestKey, "acct:") {
			delete(g.account, strings.TrimPrefix(oldestKey, "acct:"))
		} else {
			delete(g.ipWindow, oldestKey)
		}
	}
}
