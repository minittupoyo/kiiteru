package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	mbIssuer      = "https://metabrainz.org"
	mbAuthURL     = mbIssuer + "/oauth2/authorize"
	mbTokenURL    = mbIssuer + "/oauth2/token"
	mbUserinfoURL = mbIssuer + "/oauth2/userinfo"
	sessionCookie = "kiiteru_session"
	oauthCookie   = "kiiteru_oauth"
	sessionTTL    = 30 * 24 * time.Hour
)

// Login implements "Log in with MetaBrainz" (OpenID Connect, authorization code + PKCE)
// and cookie sessions. There are no passwords; the MetaBrainz account is the identity.
type Login struct {
	store      *Store
	clientID   string
	secret     string
	base       string // e.g. https://kiiteru.example.com (no trailing slash)
	signupOpen bool
	scope      string
	maxUsers   int
	key        []byte
	hc         *http.Client
}

func NewLogin(s *Store, clientID, secret, base string, signupOpen bool) (*Login, error) {
	key, err := s.SessionKey()
	if err != nil {
		return nil, err
	}
	return &Login{s, clientID, secret, strings.TrimRight(base, "/"), signupOpen, "profile", 0, key,
		&http.Client{Timeout: 10 * time.Second}}, nil
}

func (l *Login) enabled() bool { return l.clientID != "" && l.secret != "" && l.base != "" }
func (l *Login) secure() bool  { return strings.HasPrefix(l.base, "https://") }

func (l *Login) mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", l.login)
	mux.HandleFunc("GET /auth/callback", l.callback)
	mux.HandleFunc("POST /auth/logout", l.logout)
	mux.HandleFunc("GET /api/me", l.me)
	mux.HandleFunc("POST /api/me/token", l.regenerate)
}

// ---- helpers ----

func randB64(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (l *Login) sign(payload string) string {
	m := hmac.New(sha256.New, l.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (l *Login) setCookie(w http.ResponseWriter, name, val, path string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: val, Path: path, MaxAge: maxAge,
		HttpOnly: true, Secure: l.secure(), SameSite: http.SameSiteLaxMode})
}

func (l *Login) startSession(w http.ResponseWriter, uid int64) {
	p := strconv.FormatInt(uid, 10) + "." + strconv.FormatInt(time.Now().Add(sessionTTL).Unix(), 10)
	l.setCookie(w, sessionCookie, p+"."+l.sign(p), "/", int(sessionTTL.Seconds()))
}

func (l *Login) sessionUser(r *http.Request) *User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return nil
	}
	p := parts[0] + "." + parts[1]
	if subtle.ConstantTimeCompare([]byte(l.sign(p)), []byte(parts[2])) != 1 {
		return nil
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return nil
	}
	uid, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return nil
	}
	u, _ := l.store.UserByID(uid)
	return u
}

// sameOrigin is the CSRF guard for state-changing requests (on top of SameSite=Lax).
func (l *Login) sameOrigin(r *http.Request) bool {
	return r.Header.Get("Origin") == l.base
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func (l *Login) fail(w http.ResponseWriter, r *http.Request, code string) {
	noStore(w)
	http.Redirect(w, r, "/settings?e="+code, http.StatusSeeOther)
}

// ---- OAuth ----

func (l *Login) login(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !l.enabled() {
		l.fail(w, r, "disabled")
		return
	}
	state, verifier, nonce := randB64(16), randB64(32), randB64(16)
	sum := sha256.Sum256([]byte(verifier))
	l.setCookie(w, oauthCookie, state+"."+verifier+"."+nonce, "/auth", 600)
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {l.clientID},
		"redirect_uri":          {l.base + "/auth/callback"},
		"scope":                 {l.scope},
		"nonce":                 {nonce},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, mbAuthURL+"?"+q.Encode(), http.StatusFound)
}

func (l *Login) callback(w http.ResponseWriter, r *http.Request) {
	l.setCookie(w, oauthCookie, "", "/auth", -1)
	if !l.enabled() {
		l.fail(w, r, "disabled")
		return
	}
	if r.URL.Query().Get("error") != "" {
		l.fail(w, r, "denied")
		return
	}
	var cv string
	if c, err := r.Cookie(oauthCookie); err == nil {
		cv = c.Value
	}
	parts := strings.Split(cv, ".")
	if len(parts) != 3 || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(r.URL.Query().Get("state"))) != 1 || r.URL.Query().Get("code") == "" {
		l.fail(w, r, "failed")
		return
	}
	verifier, nonce := parts[1], parts[2]

	// exchange the code
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {r.URL.Query().Get("code")},
		"redirect_uri":  {l.base + "/auth/callback"},
		"code_verifier": {verifier},
	}
	treq, _ := http.NewRequest("POST", mbTokenURL, strings.NewReader(form.Encode()))
	treq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	treq.Header.Set("Accept", "application/json")
	treq.SetBasicAuth(url.QueryEscape(l.clientID), url.QueryEscape(l.secret)) // client_secret_basic
	resp, err := l.hc.Do(treq)
	if err != nil {
		log.Println("login: token request:", err)
		l.fail(w, r, "failed")
		return
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode != 200 || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" {
		log.Printf("login: token exchange failed: HTTP %d, scope=%q, headers=%v, body=%s",
			resp.StatusCode, l.scope, loggableHeaders(resp.Header), summarize(body))
		l.fail(w, r, "failed")
		return
	}

	// who is this?
	req, _ := http.NewRequest("GET", mbUserinfoURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	resp, err = l.hc.Do(req)
	if err != nil {
		log.Println("login: userinfo request:", err)
		l.fail(w, r, "failed")
		return
	}
	body, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	var info map[string]any
	if resp.StatusCode != 200 || json.Unmarshal(body, &info) != nil {
		log.Printf("login: userinfo HTTP %d: %.200s", resp.StatusCode, body)
		l.fail(w, r, "failed")
		return
	}
	sub, _ := info["sub"].(string)
	name, _ := info["username"].(string)
	name = strings.TrimSpace(name)
	if sub == "" || name == "" {
		log.Printf("login: userinfo has no sub/username: %.200s", body)
		l.fail(w, r, "failed")
		return
	}
	// The ID token came straight from the token endpoint over TLS, so its signature
	// need not be verified (OIDC Core 3.1.3.7); still check its claims and that it
	// names the same user as UserInfo.
	if tok.IDToken == "" && !strings.Contains(" "+l.scope+" ", " openid ") {
		// identity comes from UserInfo only
	} else if err := checkIDToken(tok.IDToken, l.clientID, nonce, sub); err != nil {
		log.Println("login: id_token:", err)
		l.fail(w, r, "failed")
		return
	}
	mbid := "mb:" + sub // stable even if the username changes

	u, err := l.store.UserByMBID(mbid)
	if err == nil && u == nil {
		u, err = l.store.ClaimByName(name, mbid)
	}
	if err == nil && u == nil {
		if !l.signupOpen {
			l.fail(w, r, "closed")
			return
		}
		if n, _ := l.store.CountUsers(); l.maxUsers > 0 && n >= int64(l.maxUsers) {
			l.fail(w, r, "full")
			return
		}
		if other, _ := l.store.UserByName(name); other != nil {
			l.fail(w, r, "taken")
			return
		}
		u, err = l.store.CreateLinkedUser(name, newToken(), mbid, time.Now().Unix())
	}
	if err != nil || u == nil {
		log.Println("login: user lookup:", err)
		l.fail(w, r, "failed")
		return
	}
	l.startSession(w, u.ID)
	noStore(w)
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

// ---- session API ----

func (l *Login) me(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	u := l.sessionUser(r)
	if u == nil {
		apiErr(w, 401, "Not signed in.")
		return
	}
	writeJSON(w, 200, map[string]any{"name": u.Name, "token": u.Token, "server_url": l.base})
}

func (l *Login) regenerate(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !l.sameOrigin(r) {
		apiErr(w, 403, "Bad origin.")
		return
	}
	u := l.sessionUser(r)
	if u == nil {
		apiErr(w, 401, "Not signed in.")
		return
	}
	tok := newToken()
	if err := l.store.SetToken(u.ID, tok); err != nil {
		apiErr(w, 500, "Failed to update token.")
		return
	}
	writeJSON(w, 200, map[string]any{"name": u.Name, "token": tok, "server_url": l.base})
}

func (l *Login) logout(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !l.sameOrigin(r) {
		apiErr(w, 403, "Bad origin.")
		return
	}
	l.setCookie(w, sessionCookie, "", "/", -1)
	w.WriteHeader(http.StatusNoContent)
}

// checkIDToken validates the claims of an ID token received directly from the
// token endpoint: issuer, audience, expiry, nonce and subject.
func checkIDToken(idt, clientID, nonce, sub string) error {
	parts := strings.Split(idt, ".")
	if len(parts) != 3 {
		return fmt.Errorf("malformed")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var c struct {
		Iss   string `json:"iss"`
		Sub   string `json:"sub"`
		Aud   any    `json:"aud"`
		Exp   int64  `json:"exp"`
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	aud := false
	switch a := c.Aud.(type) {
	case string:
		aud = a == clientID
	case []any:
		for _, v := range a {
			if v == clientID {
				aud = true
			}
		}
	}
	switch {
	case c.Iss != mbIssuer:
		return fmt.Errorf("bad iss %q", c.Iss)
	case !aud:
		return fmt.Errorf("bad aud")
	case c.Exp <= time.Now().Unix():
		return fmt.Errorf("expired")
	case subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(nonce)) != 1:
		return fmt.Errorf("bad nonce")
	case c.Sub != sub:
		return fmt.Errorf("sub mismatch")
	}
	return nil
}

// summarize turns an error body (often an HTML page) into a short, single-line text.
func summarize(b []byte) string {
	t := string(b)
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`(?s)<(script|style).*?</(script|style)>`),
		regexp.MustCompile(`<[^>]+>`),
		regexp.MustCompile(`\s+`),
	} {
		t = re.ReplaceAllString(t, " ")
	}
	t = strings.TrimSpace(t)
	if len(t) > 500 {
		t = t[:500] + "..."
	}
	return t
}

func loggableHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		if strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		out[k] = strings.Join(v, ",")
	}
	return out
}
