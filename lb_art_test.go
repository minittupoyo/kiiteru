package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeLB struct {
	srv    *httptest.Server
	calls  atomic.Int32
	status int
	body   map[string]any
	auth   string
	query  string
}

func newFakeLB(t *testing.T, status int, body map[string]any) *fakeLB {
	f := &fakeLB{status: status, body: body}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		f.auth = r.Header.Get("Authorization")
		f.query = r.URL.RawQuery
		if f.status == 429 {
			w.Header().Set("Retry-After", "120")
		}
		w.WriteHeader(f.status)
		if f.body != nil {
			json.NewEncoder(w).Encode(f.body)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

const (
	lbRec = "11111111-2222-3333-4444-555555555555"
	lbRel = "66666666-7777-8888-9999-000000000000"
	lbArt = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

func lbBody() map[string]any {
	return map[string]any{"artist_credit_name": "kemu", "artist_mbids": []string{lbArt}, "recording_mbid": lbRec,
		"recording_name": "地球最後の告白を", "release_mbid": lbRel, "release_name": "R", "caa_id": 123, "caa_release_mbid": lbRel}
}

func TestLBLookupUsedFirstAndSkipsMusicBrainz(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any { return nil }, nil)
	lb := newFakeLB(t, 200, lbBody())
	m := testResolver(t, mb)
	m.lbToken, m.lbBase = "secret-token", lb.srv.URL
	mp, err := m.resolve(context.Background(), rjob{artist: "kemu", track: "地球最後の告白を（feat. gumi）", release: "R"})
	if err != nil || mp.RecordingMBID != lbRec || mp.ReleaseMBID != lbRel || mp.CAAID != 123 || mp.CAAReleaseMBID != lbRel {
		t.Fatalf("%+v %v", mp, err)
	}
	if len(mp.Artists) != 1 || mp.Artists[0].ArtistCreditName != "kemu" {
		t.Fatalf("artists %+v", mp.Artists)
	}
	if len(mb.queries) != 0 {
		t.Fatalf("MusicBrainz should not be asked when ListenBrainz answers: %v", mb.queries)
	}
	if lb.auth != "Token secret-token" || !strings.Contains(lb.query, "release_name=R") {
		t.Fatalf("auth=%q query=%q", lb.auth, lb.query)
	}
}

func TestLBNotCalledWithoutToken(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any { return nil }, nil)
	lb := newFakeLB(t, 200, lbBody())
	m := testResolver(t, mb)
	m.lbBase = lb.srv.URL // no token
	m.resolve(context.Background(), rjob{artist: "kemu", track: "x"})
	if lb.calls.Load() != 0 {
		t.Fatal("must not call ListenBrainz without a token")
	}
}

func TestLBWrongTitleFallsBackToMusicBrainz(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any {
		return []map[string]any{rec("mbrec", "Other Song", 100, 0, "a", "A", [3]string{"r", "R", "Official"})}
	}, nil)
	lb := newFakeLB(t, 200, lbBody()) // answers about a different title
	m := testResolver(t, mb)
	m.lbToken, m.lbBase = "t", lb.srv.URL
	mp, _ := m.resolve(context.Background(), rjob{artist: "A", track: "Other Song"})
	if mp.RecordingMBID != "mbrec" {
		t.Fatalf("a mismatching LB answer must be ignored: %+v", mp)
	}
}

func TestLBTokenRejectedDisablesLookups(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any { return nil }, nil)
	lb := newFakeLB(t, 401, nil)
	m := testResolver(t, mb)
	m.lbToken, m.lbBase = "bad", lb.srv.URL
	m.resolve(context.Background(), rjob{artist: "A", track: "T1"})
	m.resolve(context.Background(), rjob{artist: "A", track: "T2"})
	if lb.calls.Load() != 1 || !m.lbOff {
		t.Fatalf("calls=%d off=%v", lb.calls.Load(), m.lbOff)
	}
	if len(mb.queries) == 0 {
		t.Fatal("MusicBrainz must still be used")
	}
}

func TestLBRateLimitedPausesAndFallsBack(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any { return nil }, nil)
	lb := newFakeLB(t, 429, nil)
	m := testResolver(t, mb)
	m.lbToken, m.lbBase = "t", lb.srv.URL
	m.resolve(context.Background(), rjob{artist: "A", track: "T1"})
	m.resolve(context.Background(), rjob{artist: "A", track: "T2"})
	if lb.calls.Load() != 1 {
		t.Fatalf("should pause after a 429, calls=%d", lb.calls.Load())
	}
	if time.Until(m.lbPause) < 100*time.Second {
		t.Fatalf("Retry-After ignored: %v", time.Until(m.lbPause))
	}
}

func TestLBEmptyAnswerIsAMiss(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any { return nil }, nil)
	for _, st := range []int{200, 204, 404} {
		lb := newFakeLB(t, st, map[string]any{})
		m := testResolver(t, mb)
		m.lbToken, m.lbBase = "t", lb.srv.URL
		if mp, err := m.resolve(context.Background(), rjob{artist: "A", track: "T"}); err != nil || mp.RecordingMBID != "" {
			t.Fatalf("status %d: %+v %v", st, mp, err)
		}
	}
}

// ---- iTunes artwork ----

func fakeItunes(t *testing.T, results []map[string]any) (*artworkFinder, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"resultCount": len(results), "results": results})
	}))
	t.Cleanup(srv.Close)
	a := newArtworkFinder(true, "JP")
	a.base, a.gap = srv.URL, 0
	return a, &n
}

func itunesItem(track, artist, art string) map[string]any {
	return map[string]any{"trackName": track, "artistName": artist, "collectionName": "C", "artworkUrl100": art}
}

func TestArtworkMatchAndSizeRewrite(t *testing.T) {
	a, _ := fakeItunes(t, []map[string]any{
		itunesItem("Amore (Instrumental)", "ReoNa", "https://x.test/inst/100x100bb.jpg"), // a different recording
		itunesItem("Amore", "ReoNa", "https://x.test/ok/100x100bb.jpg"),
	})
	u, err := a.find(context.Background(), "ReoNa", "Amore")
	if err != nil || u != "https://x.test/ok/250x250bb.jpg" {
		t.Fatalf("%q %v", u, err)
	}
	// decoration on our side is tolerated
	if u, _ := a.find(context.Background(), "ReoNa", "Amore（feat. X）"); u == "" {
		t.Fatal("feat. suffix should not prevent a match")
	}
}

func TestArtworkRejectsWrongArtistOrTitle(t *testing.T) {
	a, _ := fakeItunes(t, []map[string]any{
		itunesItem("Amore", "Somebody Else", "https://x.test/a/100x100bb.jpg"),
		itunesItem("Different", "ReoNa", "https://x.test/b/100x100bb.jpg"),
		itunesItem("Amore", "ReoNa", "http://insecure.test/c/100x100bb.jpg"), // not https
	})
	if u, _ := a.find(context.Background(), "ReoNa", "Amore"); u != "" {
		t.Fatalf("should be no match, got %q", u)
	}
}

func TestArtworkPassFillsMissesOnly(t *testing.T) {
	a, calls := fakeItunes(t, []map[string]any{itunesItem("Lost Song", "Doujin", "https://x.test/p/100x100bb.jpg")})
	_, s, _ := testAPI(t)
	m := NewMBResolver(s, "http://127.0.0.1:1", "t")
	m.art = a
	s.CreateUser("u", "t", 1)
	u, _ := s.UserByName("u")
	ins := func(ts int, track, mapping string) {
		s.db.Exec(`INSERT INTO listens(user_id,listened_at,inserted_at,track_name,artist_name,meta,mapping) VALUES(?,?,?,?,?,?,?)`, u.ID, ts, 1, track, "Doujin", "{}", mapping)
	}
	ins(1, "Lost Song", "{}")                      // a confirmed miss: gets a cover
	ins(2, "Lost Song ", "{}")                     // same track, other casing/space handled by lower() only: separate key is fine
	ins(3, "Found Song", `{"recording_mbid":"x"}`) // has MBIDs: never touched
	ins(4, "Pending Song", "")                     // placeholder replaced below
	s.db.Exec(`UPDATE listens SET mapping=NULL WHERE track_name='Pending Song'`)
	if w := m.artworkPass(context.Background()); w != 0 {
		t.Fatalf("backoff %v", w)
	}
	var withArt, untouched int
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE track_name='Lost Song' AND artwork='https://x.test/p/250x250bb.jpg'`).Scan(&withArt)
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE track_name IN ('Found Song','Pending Song') AND artwork IS NULL`).Scan(&untouched)
	if withArt != 1 || untouched != 2 {
		t.Fatalf("withArt=%d untouched=%d", withArt, untouched)
	}
	before := calls.Load()
	m.artworkPass(context.Background()) // everything is decided now: no more requests for them
	if calls.Load() > before+1 {        // only the whitespace variant may still be open
		t.Fatalf("looked the same tracks up again: %d -> %d", before, calls.Load())
	}
}

func TestArtworkServerErrorBacksOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer srv.Close()
	a := newArtworkFinder(true, "JP")
	a.base, a.gap = srv.URL, 0
	_, s, _ := testAPI(t)
	m := NewMBResolver(s, "http://127.0.0.1:1", "t")
	m.art = a
	s.CreateUser("u", "t", 1)
	u, _ := s.UserByName("u")
	s.db.Exec(`INSERT INTO listens(user_id,listened_at,inserted_at,track_name,artist_name,meta,mapping) VALUES(?,?,?,?,?,?,?)`, u.ID, 1, 1, "T", "A", "{}", "{}")
	if w := m.artworkPass(context.Background()); w < time.Minute {
		t.Fatalf("expected a back-off, got %v", w)
	}
	var art any
	s.db.QueryRow(`SELECT artwork FROM listens`).Scan(&art)
	if art != nil {
		t.Fatal("an error must not be recorded as 'no cover'")
	}
}

func TestArtworkURLIsServedInListens(t *testing.T) {
	_, s, h := testAPI(t)
	s.CreateUser("u", "t", 1)
	u, _ := s.UserByName("u")
	s.db.Exec(`INSERT INTO listens(user_id,listened_at,inserted_at,track_name,artist_name,meta,mapping,artwork) VALUES(?,?,?,?,?,?,?,?)`,
		u.ID, 1700000000, 1, "T", "A", `{"artist_name":"A","track_name":"T"}`, "{}", "https://x.test/p/250x250bb.jpg")
	r := httptest.NewRequest("GET", "/1/user/u/listens", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"artwork_url":"https://x.test/p/250x250bb.jpg"`) {
		t.Fatalf("%s", w.Body)
	}
	if strings.Contains(w.Body.String(), "mbid_mapping") {
		t.Fatal("a miss must not emit an mbid_mapping")
	}
}

func TestPlayingNowGetsMappingAfterResolve(t *testing.T) {
	mb := newFakeMB(t, func(q string) []map[string]any {
		return []map[string]any{rec("mbrec", "Song", 100, 0, "a", "A", [3]string{"r", "R", "Official"})}
	}, nil)
	m := testResolver(t, mb)
	m.QueueNow(rjob{artist: "A", track: "Song"})
	m.drainNow(context.Background())
	if got := m.CachedMapping("A", "Song", ""); !strings.Contains(got, "mbrec") {
		t.Fatalf("cache: %q", got)
	}
	if m.CachedMapping("A", "Other", "") != "" {
		t.Fatal("unknown track must have no mapping")
	}
}
