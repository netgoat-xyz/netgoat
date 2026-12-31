package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/bcrypt"

	dbstore "netgoat.xyz/agent/internal/database"
)

type AuthResult struct {
	Authenticated bool
	Username      string
	UserID        int
	ZeroTrustReq  bool
	SessionToken  string // Set only when an existing cookie session is authenticated.
}

// dummyPasswordHash equalizes the cost of a failed lookup and a failed password
// comparison so login timing does not disclose whether a username exists.
var dummyPasswordHash = func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("netgoat-timing-equalizer"), bcrypt.DefaultCost)
	if err != nil {
		return nil
	}
	return hash
}()

func compareDummyPassword(password string) {
	if len(dummyPasswordHash) > 0 {
		_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte(password))
	}
}

func Check(r *http.Request, db *sql.DB) *AuthResult {
	result := &AuthResult{Authenticated: false}

	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		cookie, err := r.Cookie("auth_token")
		if err == nil && cookie.Value != "" {
			if validateSession(db, cookie.Value, result) {
				result.Authenticated = true
				return result
			}
		}
		return result
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || parts[0] != "Basic" {
		return result
	}

	payload, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return result
	}
	pair := strings.SplitN(string(payload), ":", 2)
	if len(pair) != 2 {
		return result
	}

	username := pair[0]
	password := pair[1]

	if authenticateUser(db, username, password, result) {
		result.Authenticated = true
	}

	return result
}

func authenticateUser(db *sql.DB, username, password string, result *AuthResult) bool {
	var hash string
	var userID int
	var zeroTrustEnabled int

	err := db.QueryRow(
		"SELECT id, password_hash, zero_trust_enabled FROM users WHERE username = ?",
		username).Scan(&userID, &hash, &zeroTrustEnabled)

	if err != nil {
		compareDummyPassword(password)
		log.Warn().Str("user", username).Msg("Login failed: user not found")
		return false
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		log.Warn().Str("user", username).Msg("Login failed: bad password")
		return false
	}

	result.Username = username
	result.UserID = userID
	result.ZeroTrustReq = zeroTrustEnabled == 1
	return true
}

func validateSession(db *sql.DB, sessionToken string, result *AuthResult) bool {
	if strings.TrimSpace(sessionToken) == "" {
		return false
	}
	digest := sessionTokenDigest(sessionToken)
	if err := lookupSession(db, digest, result); err == nil {
		result.SessionToken = sessionToken
		return true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false
	}

	// Compatibility with sessions created before tokens were hashed at rest.
	// A successful legacy lookup upgrades the row in place.
	if err := lookupSession(db, sessionToken, result); err == nil {
		if _, updateErr := db.Exec("UPDATE user_sessions SET token = ? WHERE token = ?", digest, sessionToken); updateErr != nil {
			log.Warn().Err(updateErr).Msg("Failed to upgrade legacy session token")
		}
		result.SessionToken = sessionToken
		return true
	}
	return false
}

func lookupSession(db *sql.DB, token string, result *AuthResult) error {
	var username string
	var userID int
	var zeroTrustEnabled int
	if err := db.QueryRow(
		"SELECT id, username, zero_trust_enabled FROM users WHERE id = (SELECT user_id FROM user_sessions WHERE token = ? AND expires_at > datetime('now'))",
		token).Scan(&userID, &username, &zeroTrustEnabled); err != nil {
		return err
	}
	result.Username = username
	result.UserID = userID
	result.ZeroTrustReq = zeroTrustEnabled == 1
	return nil
}

func createSession(db *sql.DB, username string) string {
	var userID int
	if err := db.QueryRow("SELECT id FROM users WHERE username = ?", username).Scan(&userID); err != nil {
		log.Warn().Err(err).Str("user", username).Msg("Failed to create session: user not found")
		return ""
	}
	if _, err := dbstore.PruneExpiredSessions(db); err != nil {
		// Cleanup is maintenance and should not turn valid credentials into an
		// authentication outage. The insert below still surfaces failures that
		// prevent creation of the requested session.
		log.Warn().Err(err).Msg("Failed to prune expired sessions")
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		log.Error().Err(err).Msg("Failed to create session token")
		return ""
	}
	token := base64.RawURLEncoding.EncodeToString(tokenBytes)

	if _, err := db.Exec(`
		INSERT INTO user_sessions (user_id, token, expires_at)
		VALUES (?, ?, datetime('now', '+24 hours'))`,
		userID, sessionTokenDigest(token)); err != nil {
		log.Error().Err(err).Str("user", username).Msg("Failed to store session")
		return ""
	}

	return token
}

// DeleteSession removes a cookie session. It accepts both hashed and legacy
// raw tokens.
func DeleteSession(db *sql.DB, token string) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	_, err := db.Exec("DELETE FROM user_sessions WHERE token = ? OR token = ?", sessionTokenDigest(token), token)
	return err
}

func setAuthPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
}

// HandleLogin preserves the original entry point. Callers that want brute-force
// protection should use HandleLoginWithGuard.
func HandleLogin(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	HandleLoginWithGuard(w, r, db, nil)
}

func HandleLoginWithGuard(w http.ResponseWriter, r *http.Request, db *sql.DB, guard *LoginGuard) {
	HandleLoginWithGuardForIP(w, r, db, guard, loginClientIP(r))
}

// HandleLoginWithGuardForIP runs the guarded login handler while keying the
// guard on a caller-resolved client address. HTTP handlers behind trusted
// proxies should pass the resolved address so brute-force limits cannot be
// bypassed by rotating proxy connections or collapsed behind one proxy IP.
func HandleLoginWithGuardForIP(w http.ResponseWriter, r *http.Request, db *sql.DB, guard *LoginGuard, clientIP string) {
	setAuthPageHeaders(w)

	if r.Method == http.MethodGet {
		token, err := newCSRFToken()
		if err != nil {
			http.Error(w, "Unable to start login", http.StatusInternalServerError)
			return
		}
		setCSRFCookie(w, r, token)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.ReplaceAll(loginPageTemplate, "{{CSRF}}", token)))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid login request", http.StatusBadRequest)
		return
	}

	submittedCSRF := r.FormValue(csrfFormField)
	if submittedCSRF == "" {
		submittedCSRF = r.Header.Get(csrfHeaderName)
	}
	if !csrfTokenMatches(r, submittedCSRF) {
		http.Error(w, "Invalid or expired login form", http.StatusForbidden)
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	clientIP = strings.TrimSpace(clientIP)
	if clientIP == "" {
		clientIP = loginClientIP(r)
	}

	if guard != nil {
		allowed, retryAfter := guard.Allow(clientIP, username)
		if !allowed {
			seconds := int(retryAfter.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
	}

	var hash string
	err := db.QueryRow("SELECT password_hash FROM users WHERE username = ?", username).Scan(&hash)
	if err != nil {
		compareDummyPassword(password)
		if guard != nil {
			guard.RecordFailure(clientIP, username)
		}
		log.Warn().Str("user", username).Msg("Login failed: user not found")
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		if guard != nil {
			guard.RecordFailure(clientIP, username)
		}
		log.Warn().Str("user", username).Msg("Login failed: bad password")
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	if guard != nil {
		guard.Reset(clientIP, username)
	}

	token := createSession(db, username)
	if token == "" {
		http.Error(w, "Unable to create session", http.StatusInternalServerError)
		return
	}

	clearCSRFCookie(w, r)
	http.SetCookie(w, authCookie(r, token, 24*60*60))
	http.Redirect(w, r, "/", http.StatusFound)
}

// HandleLogout invalidates the current cookie session. Only POST is accepted;
// SameSite=Strict session cookies are not sent on cross-site POSTs.
func HandleLogout(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if cookie, err := r.Cookie("auth_token"); err == nil && cookie.Value != "" {
		if err := DeleteSession(db, cookie.Value); err != nil {
			log.Warn().Err(err).Msg("Failed to delete session")
		}
	}
	clearAuthCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func RequireZeroTrustChallenge(result *AuthResult, globalEnabled bool, verified bool) bool {
	if result == nil || !result.Authenticated {
		return false
	}
	return globalEnabled && result.ZeroTrustReq && !verified
}

const loginPageTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Zero-Trust Gateway</title>
  <style>
    :root { color-scheme: dark; }
    * { box-sizing: border-box; }
    body { margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px; background: #0b0c0e; color: #e7e7ea; font: 15px/1.5 ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif; }
    .card { width: min(400px, calc(100vw - 48px)); border: 1px solid #26272b; border-radius: 14px; background: #131417; padding: 32px; box-shadow: 0 24px 80px rgba(0,0,0,.45); }
    .mark { display: grid; place-items: center; width: 44px; height: 44px; border-radius: 12px; background: #1c1e22; border: 1px solid #2a2d32; font-size: 20px; margin-bottom: 22px; }
    h1 { margin: 0 0 6px; font-size: 20px; letter-spacing: -.01em; }
    p.sub { margin: 0 0 26px; color: #8b8d94; font-size: 13px; }
    label { display: block; margin-bottom: 6px; color: #a6a8af; font-size: 12px; font-weight: 600; letter-spacing: .02em; text-transform: uppercase; }
    input { width: 100%; margin-bottom: 16px; padding: 11px 12px; border: 1px solid #2b2e34; border-radius: 9px; background: #0e0f12; color: #f2f2f4; font: inherit; outline: none; }
    input:focus { border-color: #6366f1; box-shadow: 0 0 0 3px rgba(99,102,241,.18); }
    button { width: 100%; padding: 11px 12px; border: 0; border-radius: 9px; background: #6366f1; color: white; font: inherit; font-weight: 600; cursor: pointer; }
    button:hover { background: #7577f5; }
    .foot { margin-top: 22px; padding-top: 18px; border-top: 1px solid #222428; color: #71737a; font-size: 12px; text-align: center; }
  </style>
</head>
<body>
  <main class="card">
    <div class="mark" aria-hidden="true">N</div>
    <h1>Zero-Trust Gateway</h1>
    <p class="sub">Authorize this session to continue.</p>
    <form method="POST" action="/login">
      <input type="hidden" name="csrf_token" value="{{CSRF}}">
      <label for="username">Identity</label>
      <input id="username" name="username" autocomplete="username" autocapitalize="none" spellcheck="false" required>
      <label for="password">Access token</label>
      <input id="password" name="password" type="password" autocomplete="current-password" required>
      <button type="submit">Authorize session</button>
    </form>
    <p class="foot">Least privilege. All actions are logged.</p>
  </main>
</body>
</html>`
