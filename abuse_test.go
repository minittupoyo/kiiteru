package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testAPI(t *testing.T) (*API, *Store, http.Handler) {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := NewAPI(s, NewMBResolver(s, "http://127.0.0.1:1", "test"))
	return a, s, a.Routes()
}

func submit(h http.Handler, tok string, n, base int) *httptest.ResponseRecorder {
	var items []string
	for i := 0; i < n; i++ {
		items = append(items, fmt.Sprintf(`{"listened_at":%d,"track_metadata":{"artist_name":"A","track_name":"T%d"}}`, 1700000000+base+i, base+i))
	}
	r := httptest.NewRequest("POST", "/1/submit-listens", strings.NewReader(`{"listen_type":"import","payload":[`+strings.Join(items, ",")+`]}`))
	r.Header.Set("Authorization", "Token "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestLimiterRefills(t *testing.T) {
	l := newLimiter(10, 2)
	for i := 0; i < 2; i++ {
		if ok, _ := l.allow("k"); !ok {
			t.Fatal("burst should pass")
		}
	}
	ok, wait := l.allow("k")
	if ok || wait <= 0 || wait > 200*time.Millisecond {
		t.Fatalf("third call: ok=%v wait=%v", ok, wait)
	}
	if ok, _ := l.allow("other"); !ok {
		t.Fatal("keys are independent")
	}
	time.Sleep(150 * time.Millisecond)
	if ok, _ := l.allow("k"); !ok {
		t.Fatal("should refill")
	}
}

func TestDailyLimit(t *testing.T) {
	a, s, h := testAPI(t)
	a.lim.DailyListens = 10
	s.CreateUser("u", "tok", 1)
	if w := submit(h, "tok", 8, 0); w.Code != 200 {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	w := submit(h, "tok", 5, 100) // 8+5 > 10
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("over limit: %d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	u, _ := s.UserByName("u")
	if n, _ := s.CountListens(u.ID); n != 8 {
		t.Fatalf("a rejected request must store nothing, have %d", n)
	}
	if w := submit(h, "tok", 2, 200); w.Code != 200 { // exactly at the limit
		t.Fatalf("at limit: %d", w.Code)
	}
}

func TestTokenRateLimit(t *testing.T) {
	_, s, h := testAPI(t)
	s.CreateUser("u", "tok", 1)
	got429 := false
	for i := 0; i < 60; i++ {
		if submit(h, "tok", 1, i).Code == 429 {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("a burst of 60 requests should hit the per-token limit")
	}
	// another token is unaffected
	s.CreateUser("v", "tok2", 1)
	if w := submit(h, "tok2", 1, 0); w.Code != 200 {
		t.Fatalf("other token: %d", w.Code)
	}
}

func TestQueueCapSkipsMatching(t *testing.T) {
	_, s, _ := testAPI(t)
	s.CreateUser("u", "tok", 1)
	u, _ := s.UserByName("u")
	var ls []Listen
	for i := 0; i < 5; i++ {
		ls = append(ls, Listen{ListenedAt: int64(1700000000 + i), TrackName: fmt.Sprint("T", i), ArtistName: "A", Meta: []byte(`{}`)})
	}
	if _, err := s.InsertListens(u.ID, ls, 1, 3); err != nil {
		t.Fatal(err)
	}
	var queued, skipped int
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping IS NULL`).Scan(&queued)
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping='{}'`).Scan(&skipped)
	if queued != 3 || skipped != 2 {
		t.Fatalf("queued=%d skipped=%d", queued, skipped)
	}
}

func TestResolverRoundRobin(t *testing.T) {
	_, s, _ := testAPI(t)
	s.CreateUser("flood", "t1", 1)
	s.CreateUser("quiet", "t2", 1)
	f, _ := s.UserByName("flood")
	q, _ := s.UserByName("quiet")
	var ls []Listen
	for i := 0; i < 200; i++ {
		ls = append(ls, Listen{ListenedAt: int64(1700000000 + i), TrackName: fmt.Sprint("F", i), ArtistName: "A", Meta: []byte(`{}`)})
	}
	s.InsertListens(f.ID, ls, 1, 0)
	s.InsertListens(q.ID, []Listen{{ListenedAt: 1800000000, TrackName: "Q", ArtistName: "B", Meta: []byte(`{}`)}}, 1, 0)

	rows, err := s.db.Query(`SELECT user_id FROM listens WHERE id IN (SELECT MAX(id) FROM listens WHERE mapping IS NULL GROUP BY user_id) ORDER BY id LIMIT 50`)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]int{}
	for rows.Next() {
		var uid int64
		rows.Scan(&uid)
		seen[uid]++
	}
	if seen[q.ID] != 1 || seen[f.ID] != 1 {
		t.Fatalf("each user should get one slot per round, got %v", seen)
	}
}

func TestAuthRateLimit(t *testing.T) {
	_, _, h := testAPI(t)
	hit := false
	for i := 0; i < 20; i++ {
		r := httptest.NewRequest("GET", "/auth/login", nil)
		r.Header.Set("CF-Connecting-IP", "203.0.113.9")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == 429 {
			hit = true
			break
		}
	}
	if !hit {
		t.Fatal("login attempts should be limited per IP")
	}
	r := httptest.NewRequest("GET", "/healthz", nil)
	r.Header.Set("CF-Connecting-IP", "203.0.113.9")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("healthz must not be limited: %d", w.Code)
	}
}
