package web

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The admin part of the dashboard (the Transcriber settings) sits behind
// dashboard.admin-password. A login sets a signed cookie: for the browser
// session, or for 30 days with "Remember me". The cookie holds only an expiry
// and an HMAC of it, keyed by a secret kept in the database (so it survives
// restarts) and by the configured password (so changing the password logs
// everyone out). Without a configured password the admin part is read-only.

const (
	adminCookie     = "vq_admin"
	sessionTTL      = 12 * time.Hour // without "remember me"
	rememberTTL     = 30 * 24 * time.Hour
	secretProperty  = "dashboard.session-secret"
	pbkdf2Prefix    = "pbkdf2-sha256$"
	pbkdf2Iter      = 600000
	loginMaxFails   = 5
	loginLockWindow = 15 * time.Minute
)

// HashPassword returns the form of a password to put in
// dashboard.admin-password: pbkdf2-sha256$<iterations>$<salt hex>$<key hex>.
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%d$%x$%x", pbkdf2Prefix, pbkdf2Iter, salt, key), nil
}

// checkPassword compares a typed password with dashboard.admin-password, which
// is either a HashPassword result or the password in clear text.
func checkPassword(configured, typed string) bool {
	if configured == "" {
		return false
	}
	if !strings.HasPrefix(configured, pbkdf2Prefix) {
		a, b := sha256.Sum256([]byte(configured)), sha256.Sum256([]byte(typed))
		return subtle.ConstantTimeCompare(a[:], b[:]) == 1
	}
	parts := strings.Split(strings.TrimPrefix(configured, pbkdf2Prefix), "$")
	if len(parts) != 3 {
		return false
	}
	iter, err1 := strconv.Atoi(parts[0])
	salt, err2 := hex.DecodeString(parts[1])
	want, err3 := hex.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || iter < 1 || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, typed, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// adminAuth signs and checks admin sessions and limits login attempts.
type adminAuth struct {
	password string // as configured; "" = no admin login
	key      []byte // HMAC key of the session cookies
	now      func() time.Time
	// failDelay slows each wrong password down
	failDelay time.Duration

	mu    sync.Mutex
	fails map[string][]time.Time // failed logins per client address
}

// newAdminAuth builds the admin login over the configured password. The
// session secret is read from (or created in) rtpmon_property; without a
// database a random one lasts until restart.
func newAdminAuth(db *sql.DB, password string) *adminAuth {
	a := &adminAuth{password: password, now: time.Now, failDelay: 500 * time.Millisecond, fails: map[string][]time.Time{}}
	if password == "" {
		return a
	}
	secret, err := sessionSecret(db)
	if err != nil {
		slog.Warn("admin session secret not stored: admin logins end at restart", "err", err)
		secret = make([]byte, 32)
		rand.Read(secret)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(password))
	a.key = mac.Sum(nil)
	return a
}

func sessionSecret(db *sql.DB) ([]byte, error) {
	if db == nil {
		return nil, errors.New("no database")
	}
	var value string
	err := db.QueryRow("SELECT value FROM rtpmon_property WHERE name = ?", secretProperty).Scan(&value)
	if err == nil {
		if b, derr := hex.DecodeString(value); derr == nil && len(b) >= 32 {
			return b, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO rtpmon_property (name, value) VALUES (?, ?)", secretProperty, hex.EncodeToString(b)); err != nil {
		return nil, err
	}
	return b, nil
}

// configured reports whether an admin password is set.
func (a *adminAuth) configured() bool { return a.password != "" }

func (a *adminAuth) sign(expiry int64) string {
	mac := hmac.New(sha256.New, a.key)
	fmt.Fprintf(mac, "v1.%d", expiry)
	return fmt.Sprintf("v1.%d.%s", expiry, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
}

// isAdmin reports whether the request carries a valid, unexpired session.
func (a *adminAuth) isAdmin(r *http.Request) bool {
	if !a.configured() {
		return false
	}
	c, err := r.Cookie(adminCookie)
	if err != nil {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return false
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || a.now().Unix() >= expiry {
		return false
	}
	return hmac.Equal([]byte(a.sign(expiry)), []byte(c.Value))
}

func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// locked reports whether a client failed too often lately; recent failures
// are pruned on the way.
func (a *adminAuth) locked(addr string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := a.now().Add(-loginLockWindow)
	for k, ts := range a.fails {
		kept := ts[:0]
		for _, t := range ts {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(a.fails, k)
		} else {
			a.fails[k] = kept
		}
	}
	return len(a.fails[addr]) >= loginMaxFails
}

func (a *adminAuth) fail(addr string) {
	a.mu.Lock()
	a.fails[addr] = append(a.fails[addr], a.now())
	a.mu.Unlock()
}

// secureRequest reports whether the browser reached us over HTTPS (directly
// or through a reverse proxy that says so): the cookie is then Secure.
func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func cookiePath(r *http.Request) string { return basePrefix(r) + "/ui/" }

// setSession sets the admin cookie: a browser-session cookie, or one kept
// for 30 days when remember is set.
func (a *adminAuth) setSession(w http.ResponseWriter, r *http.Request, remember bool) {
	ttl := sessionTTL
	if remember {
		ttl = rememberTTL
	}
	expiry := a.now().Add(ttl).Unix()
	c := &http.Cookie{
		Name: adminCookie, Value: a.sign(expiry), Path: cookiePath(r),
		HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode,
	}
	if remember {
		c.MaxAge = int(ttl.Seconds())
	}
	http.SetCookie(w, c)
}

func clearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: "", Path: cookiePath(r), MaxAge: -1,
		HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode})
}

// safeNext keeps a post-login target inside the dashboard.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/ui/") || strings.ContainsAny(next, "\\\r\n") {
		return "/ui/summary"
	}
	return next
}

// requireAdmin wraps an admin handler: without a session, a GET goes to the
// login page and anything else is refused. Without a configured password the
// handler runs read-only (it checks a.admin itself).
func (a *App) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.auth.configured() && !a.auth.isAdmin(r) {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, basePrefix(r)+"/ui/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			http.Error(w, "admin login required", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	data := map[string]any{
		"Next":       safeNext(q.Get("next")),
		"Configured": a.auth.configured(),
		"Error":      q.Get("error"),
		"LoggedIn":   a.auth.isAdmin(r),
	}
	a.render(w, r, "login.html", pageData{Nav: "login", Title: "Admin login", Data: data})
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.FormValue("next"))
	back := func(msg string) {
		http.Redirect(w, r, basePrefix(r)+"/ui/login?next="+url.QueryEscape(next)+"&error="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	if !sameSite(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !a.auth.configured() {
		back("No admin password is configured (dashboard.admin-password).")
		return
	}
	addr := clientAddr(r)
	if a.auth.locked(addr) {
		back("Too many failed attempts. Try again in 15 minutes.")
		return
	}
	if !checkPassword(a.auth.password, r.FormValue("password")) {
		a.auth.fail(addr)
		slog.Warn("admin login failed", "client", addr)
		time.Sleep(a.auth.failDelay)
		back("Wrong password.")
		return
	}
	a.auth.setSession(w, r, r.FormValue("remember") == "on")
	slog.Info("admin logged in", "client", addr, "remember", r.FormValue("remember") == "on")
	http.Redirect(w, r, basePrefix(r)+next, http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	clearSession(w, r)
	http.Redirect(w, r, basePrefix(r)+"/ui/summary", http.StatusSeeOther)
}
