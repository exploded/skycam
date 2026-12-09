package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/exploded/skycam/internal/upload"
)

func newTest(t *testing.T) (*httptest.Server, Config) {
	t.Helper()
	loginFailDelay = 0
	cfg := Config{Token: "tok", User: "james", Password: "pw", DataDir: t.TempDir(),
		ReportBaseURL: "https://deepspaceplace.com/reports/", Loc: time.UTC,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, cfg
}

func do(t *testing.T, method, url, auth string, body []byte, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	switch auth {
	case "pi":
		req.Header.Set("Authorization", "Bearer tok")
	case "viewer":
		req.SetBasicAuth("james", "pw")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// noFollow shows redirects to the test instead of following them.
var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

var fakeJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}

func TestAuth(t *testing.T) {
	srv, _ := newTest(t)
	for _, c := range []struct{ method, path, auth string }{
		{"POST", "/api/frame", ""}, {"POST", "/api/frame", "viewer"},
		{"GET", "/image.jpg", ""}, {"GET", "/image.jpg", "pi"}, {"GET", "/live.mjpg", ""},
	} {
		r := do(t, c.method, srv.URL+c.path, c.auth, fakeJPEG, nil)
		if r.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s as %q: %d", c.method, c.path, c.auth, r.StatusCode)
		}
		// A challenge is what made Safari pop up its own login box.
		if h := r.Header.Get("WWW-Authenticate"); h != "" {
			t.Errorf("%s %s as %q asks for basic auth: %s", c.method, c.path, c.auth, h)
		}
	}
	// A page sends the browser to sign in, and back afterwards.
	for _, auth := range []string{"", "pi"} {
		r := do(t, "GET", srv.URL+"/nights", auth, nil, map[string]string{"Accept": "text/html"})
		if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/login?next=%2Fnights" {
			t.Errorf("/nights as %q: %d to %q", auth, r.StatusCode, r.Header.Get("Location"))
		}
	}
	// htmx's refresh is told to load the whole sign-in page.
	r := do(t, "GET", srv.URL+"/partials/latest", "", nil, map[string]string{"Accept": "text/html", "HX-Request": "true"})
	if r.StatusCode != http.StatusUnauthorized || r.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("htmx refresh: %d, HX-Redirect %q", r.StatusCode, r.Header.Get("HX-Redirect"))
	}
}

func sessionFrom(t *testing.T, r *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range r.Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatalf("no session cookie (status %d)", r.StatusCode)
	return nil
}

func TestSignIn(t *testing.T) {
	srv, cfg := newTest(t)
	const year = 364 * 24 * 60 * 60
	form := func(user, pw, next string, hdr map[string]string) *http.Response {
		h := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
		maps.Copy(h, hdr)
		body := url.Values{"username": {user}, "password": {pw}, "next": {next}}.Encode()
		return do(t, "POST", srv.URL+"/login", "", []byte(body), h)
	}
	// The cookie is sent by hand: a jar won't send a Secure cookie over http.
	get := func(path, cookie string) *http.Response {
		return do(t, "GET", srv.URL+path, "", nil, map[string]string{"Accept": "text/html", "Cookie": sessionCookie + "=" + cookie})
	}

	r := do(t, "GET", srv.URL+"/login?next=/live", "", nil, nil)
	page, _ := io.ReadAll(r.Body)
	for _, want := range []string{`autocomplete="username"`, `autocomplete="current-password"`, `name="next" value="/live"`} {
		if !strings.Contains(string(page), want) {
			t.Errorf("sign-in page lacks %s", want)
		}
	}

	if r := form("james", "wrong", "/nights", nil); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
		t.Fatalf("wrong password: %d, cookies %v", r.StatusCode, r.Cookies())
	}
	r = form("james", "pw", "/nights", nil)
	if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/nights" {
		t.Fatalf("sign in: %d to %q", r.StatusCode, r.Header.Get("Location"))
	}
	c := sessionFrom(t, r)
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge < year {
		t.Errorf("cookie: %+v", c)
	}
	r = get("/nights", c.Value)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("signed in /nights: %d", r.StatusCode)
	}
	if len(r.Cookies()) != 0 {
		t.Error("a fresh cookie was re-issued")
	}
	if r := get("/login?next=/live", c.Value); r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/live" {
		t.Errorf("signed in /login: %d to %q", r.StatusCode, r.Header.Get("Location"))
	}

	s := &Server{cfg: cfg, key: sessionKey(cfg)}
	moved := cfg
	moved.Password = "changed"
	old := &Server{cfg: moved, key: sessionKey(moved)}
	exp, sig, _ := strings.Cut(c.Value, ".")
	n, _ := strconv.ParseInt(exp, 10, 64)
	for name, v := range map[string]string{
		"tampered":     strconv.FormatInt(n+86400, 10) + "." + sig,
		"expired":      s.sign(time.Now().Add(-time.Minute).Unix()),
		"old password": old.sign(time.Now().Add(sessionLife).Unix()),
		"garbage":      "abc",
	} {
		if r := get("/nights", v); r.StatusCode != http.StatusSeeOther {
			t.Errorf("%s cookie: %d", name, r.StatusCode)
		}
	}

	// A cookie used again after a while gets a full year again.
	r = get("/nights", s.sign(time.Now().Add(300*24*time.Hour).Unix()))
	if r.StatusCode != http.StatusOK || sessionFrom(t, r).MaxAge < year {
		t.Errorf("renewal: %d", r.StatusCode)
	}

	for _, next := range []string{"//evil.example/", `/\evil.example`, "https://evil.example/", ""} {
		if r := form("james", "pw", next, nil); r.Header.Get("Location") != "/" {
			t.Errorf("next %q sent to %q", next, r.Header.Get("Location"))
		}
	}
	if r := form("james", "pw", "/", map[string]string{"Sec-Fetch-Site": "cross-site"}); r.StatusCode != http.StatusForbidden {
		t.Errorf("sign-in posted from another site: %d", r.StatusCode)
	}

	r = do(t, "POST", srv.URL+"/logout", "", nil, nil)
	if r.StatusCode != http.StatusSeeOther || sessionFrom(t, r).MaxAge >= 0 {
		t.Errorf("sign out: %d", r.StatusCode)
	}
}

func TestFrameAndHealth(t *testing.T) {
	srv, cfg := newTest(t)
	if r := do(t, "GET", srv.URL+"/health/pi", "", nil, nil); r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("pi health before contact: %d", r.StatusCode)
	}
	st, _ := json.Marshal(upload.StatusJSON{Time: time.Now(), Roof: "OPEN", Rain: "SAFE", Sky: "clear", Stars: 512})
	if r := do(t, "POST", srv.URL+"/api/frame", "pi", fakeJPEG, map[string]string{"X-Skycam-Status": string(st)}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("post frame: %d", r.StatusCode)
	}
	if r := do(t, "GET", srv.URL+"/health/pi", "", nil, nil); r.StatusCode != 200 {
		t.Fatalf("pi health after contact: %d", r.StatusCode)
	}
	r := do(t, "GET", srv.URL+"/", "viewer", nil, nil)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || !strings.Contains(string(b), "OPEN") || !strings.Contains(string(b), "512 stars") {
		t.Fatalf("home %d: %s", r.StatusCode, b)
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.DataDir, "latest.jpg")); !bytes.Equal(got, fakeJPEG) {
		t.Fatal("latest frame not saved")
	}
}

func TestDemandWakesOnViewer(t *testing.T) {
	srv, _ := newTest(t)
	got := make(chan bool, 1)
	go func() {
		r := do(t, "GET", srv.URL+"/api/demand?wait=10", "pi", nil, nil)
		var d struct{ Live bool }
		json.NewDecoder(r.Body).Decode(&d)
		got <- d.Live
	}()
	time.Sleep(200 * time.Millisecond)
	// A viewer opens the stream; the long poll should return live at once.
	req, _ := http.NewRequest("GET", srv.URL+"/live.mjpg", nil)
	req.SetBasicAuth("james", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	select {
	case live := <-got:
		if !live {
			t.Fatal("demand said not live with a viewer watching")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long poll did not wake for the viewer")
	}
	// A live frame from the Pi reaches the viewer.
	do(t, "POST", srv.URL+"/api/live", "pi", fakeJPEG, nil)
	buf := make([]byte, 512)
	n, _ := resp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "--skycamframe") {
		t.Fatalf("stream: %q", buf[:n])
	}
}

func TestNightListsReport(t *testing.T) {
	srv, cfg := newTest(t)
	n, _ := json.Marshal(upload.NightJSON{Night: "20261023", Summary: "Clear all night",
		TimelapseURL: "https://bucket.s3.amazonaws.com/skycam/nights/20261023/allsky-20261023.mp4"})
	if r := do(t, "POST", srv.URL+"/api/night", "pi", n, nil); r.StatusCode != http.StatusNoContent {
		t.Fatalf("post night: %d", r.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "nights.json")); err != nil {
		t.Fatalf("night list not saved: %v", err)
	}
	r := do(t, "GET", srv.URL+"/nights", "viewer", nil, nil)
	page, _ := io.ReadAll(r.Body)
	r.Body.Close()
	for _, want := range []string{`href="https://deepspaceplace.com/reports/2026-10-23"`, "Clear all night"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("nights page lacks %s", want)
		}
	}
	bad, _ := json.Marshal(upload.NightJSON{Night: "../../x"})
	if r := do(t, "POST", srv.URL+"/api/night", "pi", bad, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad night name accepted: %d", r.StatusCode)
	}
}
