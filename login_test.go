package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testLogin(t *testing.T) (*Login, *Store, http.Handler) {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := NewLogin(s, "id", "secret", "https://example.test", false)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	l.mount(mux)
	return l, s, mux
}

func do(h http.Handler, method, path, origin string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sessionFor(l *Login, uid int64) *http.Cookie {
	w := httptest.NewRecorder()
	l.startSession(w, uid)
	return w.Result().Cookies()[0]
}

func TestSessionAndToken(t *testing.T) {
	l, s, h := testLogin(t)
	s.CreateUser("alice", "tok-old", 1)
	u, _ := s.UserByName("alice")
	c := sessionFor(l, u.ID)

	if w := do(h, "GET", "/api/me", "", nil); w.Code != 401 {
		t.Fatalf("no cookie: %d", w.Code)
	}
	w := do(h, "GET", "/api/me", "", c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "tok-old") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("me: %d %s", w.Code, w.Body)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags: %+v", c)
	}

	// tampered cookie
	bad := *c
	bad.Value = c.Value[:len(c.Value)-2] + "xx"
	if w := do(h, "GET", "/api/me", "", &bad); w.Code != 401 {
		t.Fatalf("tampered: %d", w.Code)
	}

	// CSRF guard: wrong or missing Origin is rejected and does not change the token
	for _, o := range []string{"", "https://evil.test"} {
		if w := do(h, "POST", "/api/me/token", o, c); w.Code != 403 {
			t.Fatalf("origin %q: %d", o, w.Code)
		}
	}
	if u2, _ := s.UserByName("alice"); u2.Token != "tok-old" {
		t.Fatal("token changed by forged request")
	}

	w = do(h, "POST", "/api/me/token", "https://example.test", c)
	u2, _ := s.UserByName("alice")
	if w.Code != 200 || u2.Token == "tok-old" || !strings.Contains(w.Body.String(), u2.Token) {
		t.Fatalf("regen: %d %s", w.Code, w.Body)
	}
	if old, _ := s.UserByToken("tok-old"); old != nil {
		t.Fatal("old token still valid")
	}
	if w := do(h, "POST", "/auth/logout", "https://evil.test", c); w.Code != 403 {
		t.Fatalf("logout csrf: %d", w.Code)
	}
	if w := do(h, "POST", "/auth/logout", "https://example.test", c); w.Code != 204 {
		t.Fatalf("logout: %d", w.Code)
	}
}

func TestLoginRedirectUsesPKCE(t *testing.T) {
	_, _, h := testLogin(t)
	w := do(h, "GET", "/auth/login", "", nil)
	loc := w.Header().Get("Location")
	for _, want := range []string{"https://metabrainz.org/oauth2/authorize?", "response_type=code", "client_id=id",
		"redirect_uri=https%3A%2F%2Fexample.test%2Fauth%2Fcallback", "scope=profile", "nonce=", "code_challenge_method=S256", "state="} {
		if !strings.Contains(loc, want) {
			t.Errorf("missing %q in %s", want, loc)
		}
	}
	if strings.Contains(loc, "secret") {
		t.Error("client secret leaked into redirect")
	}
}

func TestCallbackRejectsBadState(t *testing.T) {
	_, _, h := testLogin(t)
	w := do(h, "GET", "/auth/callback?code=x&state=nope", "", &http.Cookie{Name: oauthCookie, Value: "abc.def.ghi"})
	if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "e=failed") {
		t.Fatalf("%d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestClaimByName(t *testing.T) {
	_, s, _ := testLogin(t)
	s.CreateUser("Bob", "t", 1)
	u, err := s.ClaimByName("bob", "mb:1") // names are case-insensitive
	if err != nil || u == nil || u.Name != "Bob" {
		t.Fatalf("claim: %v %v", u, err)
	}
	if u, _ := s.ClaimByName("bob", "mb:2"); u != nil {
		t.Fatal("an already linked user must not be claimable again")
	}
}

func idToken(claims string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

func TestCheckIDToken(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	ok := fmt.Sprintf(`{"iss":"https://metabrainz.org","sub":"12345","aud":"cid","exp":%d,"nonce":"n1","username":"alice"}`, exp)
	if err := checkIDToken(idToken(ok), "cid", "n1", "12345"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ cid, nonce, sub, claims string }{
		"nonce":   {"cid", "other", "12345", ok},
		"aud":     {"someone-else", "n1", "12345", ok},
		"sub":     {"cid", "n1", "999", ok},
		"iss":     {"cid", "n1", "12345", strings.Replace(ok, "https://metabrainz.org", "https://evil.test", 1)},
		"expired": {"cid", "n1", "12345", strings.Replace(ok, fmt.Sprint(exp), "1000", 1)},
	}
	for name, c := range cases {
		if err := checkIDToken(idToken(c.claims), c.cid, c.nonce, c.sub); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := checkIDToken("", "cid", "n1", "12345"); err == nil {
		t.Error("empty token accepted")
	}
}
