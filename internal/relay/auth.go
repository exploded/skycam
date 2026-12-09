package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Viewers sign in on /login and get a signed cookie that lasts a year.
// Basic auth was used before, but iOS Safari forgets it whenever it drops
// the tab, so it asked again and again. Basic is still accepted from
// scripts that send it up front; the relay never asks for it, so no
// browser shows its own login box.

const (
	sessionCookie = "skycam_session"
	sessionLife   = 365 * 24 * time.Hour
	// A cookie older than this is re-issued with a full life, so a device
	// used at least once a year stays signed in.
	renewAfter = 24 * time.Hour
)

// loginFailDelay slows password guessing; nothing in front of the relay
// limits the rate.
var loginFailDelay = time.Second

// sessionKey signs the cookie. Changing the login signs every device out.
// The Pi's token, long and random, keeps a stolen cookie from being used
// to guess the password offline.
func sessionKey(cfg Config) []byte {
	h := sha256.Sum256([]byte("skycam-session\x00" + cfg.Token + "\x00" + cfg.User + "\x00" + cfg.Password))
	return h[:]
}

// sign makes the cookie value for a session ending at exp (Unix seconds).
func (s *Server) sign(exp int64) string {
	e := strconv.FormatInt(exp, 10)
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(e))
	return e + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// session reports when r's session ends, if it has a valid one.
func (s *Server) session(r *http.Request) (time.Time, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || s.cfg.Password == "" {
		return time.Time{}, false
	}
	e, _, _ := strings.Cut(c.Value, ".")
	exp, err := strconv.ParseInt(e, 10, 64)
	if err != nil || !hmac.Equal([]byte(c.Value), []byte(s.sign(exp))) {
		return time.Time{}, false
	}
	end := time.Unix(exp, 0)
	return end, time.Now().Before(end)
}

func (s *Server) setSession(w http.ResponseWriter) {
	end := time.Now().Add(sessionLife)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: s.sign(end.Unix()), Path: "/",
		Expires: end, MaxAge: int(sessionLife / time.Second),
		// Caddy serves the site over HTTPS only. Lax, not Strict, so a link
		// in from another site still arrives signed in.
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) loginOK(user, pw string) bool {
	u := subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.User)) == 1
	p := subtle.ConstantTimeCompare([]byte(pw), []byte(s.cfg.Password)) == 1
	return s.cfg.Password != "" && u && p
}

func (s *Server) viewer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if end, ok := s.session(r); ok {
			if time.Until(end) < sessionLife-renewAfter {
				s.setSession(w)
			}
		} else if u, p, ok := r.BasicAuth(); !ok || !s.loginOK(u, p) {
			s.signInFirst(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// signInFirst answers a viewer request that has no session.
func (s *Server) signInFirst(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Header.Get("HX-Request") == "true":
		// htmx would follow a redirect and swap the sign-in page into the
		// panel; HX-Redirect makes it load the whole page instead.
		w.Header().Set("HX-Redirect", "/login")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	case r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html"):
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
	default:
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}
}

// safeNext keeps the page to return to after signing in on this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, `/\`) {
		return "/"
	}
	return next
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if _, ok := s.session(r); ok {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.renderLogin(w, http.StatusOK, next, "", "")
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	user, pw := r.PostFormValue("username"), r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))
	if !s.loginOK(user, pw) {
		s.cfg.Log.Info("sign-in failed", "from", r.Header.Get("X-Forwarded-For"))
		time.Sleep(loginFailDelay)
		s.renderLogin(w, http.StatusUnauthorized, next, user, "Wrong username or password.")
		return
	}
	s.setSession(w)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, next, user, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	s.renderStatus(w, status, "login", "base", map[string]any{
		"Title": "Sign in", "Login": true, "Next": next, "User": user, "Error": msg})
}
