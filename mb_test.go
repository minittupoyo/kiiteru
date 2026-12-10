package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTitleVariants(t *testing.T) {
	cases := map[string][]string{
		"地球最後の告白を（feat. gumi）":        []string{"地球最後の告白を(feat. gumi)", "地球最後の告白を"},
		"aria（feat. ねんね）":             []string{"aria(feat. ねんね)", "aria"},
		"Song - 2011 Remaster":        []string{"Song - 2011 Remaster", "Song"},
		"Song (Remastered 2009)":      []string{"Song (Remastered 2009)", "Song"},
		"Song (feat. X) [Remastered]": []string{"Song (feat. X) [Remastered]", "Song (feat. X)", "Song"},
		"Ｈｅｌｌｏ　Ｗｏｒｌｄ":                 []string{"Hello World"},
		"一冊のアロー【公式・full】":             []string{"一冊のアロー【公式・full】", "一冊のアロー"},
		"【ハミダシクリエイティブ凸op】一冊のアロー":      []string{"【ハミダシクリエイティブ凸op】一冊のアロー", "一冊のアロー"},
		"Song (Live)":         []string{"Song (Live)"}, // a different recording: never stripped
		"Song (Instrumental)": []string{"Song (Instrumental)"},
		"曲名（off vocal ver.）":  []string{"曲名(off vocal ver.)"},
		"Plain":               []string{"Plain"},
	}
	for in, want := range cases {
		got := titleVariants(in)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestArtistPieces(t *testing.T) {
	cases := map[string][]string{
		"せきこみごはん、初音ミク":       {"せきこみごはん", "初音ミク"},
		"*luna feat. ゆある":    {"*luna", "ゆある"},
		"日曜日のメゾンデ、礼衣、ナユタン星人": {"日曜日のメゾンデ", "礼衣", "ナユタン星人"},
		"A & B":   {"A", "B"},
		"ＹＯＡＳＯＢＩ": {"YOASOBI"},
		"Ado":     {"Ado"},
	}
	for in, want := range cases {
		if got := artistPieces(in); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestFoldKey(t *testing.T) {
	if foldKey("Ｈｅｌｌｏ, World!") != foldKey("hello world") {
		t.Fatal("width, case and punctuation should fold")
	}
	if foldKey("Song") == foldKey("Song (Live)") {
		t.Fatal("different titles must stay different")
	}
}

// fakeMB answers search and lookup like musicbrainz.org, recording what was asked.
type fakeMB struct {
	mu        sync.Mutex
	queries   []string
	status    int // forced status for every request when non-zero
	failFirst int // answer the first N requests with 503, then behave normally
	srv       *httptest.Server
}

func rec(id, title string, score int, length int64, artistID, artistName string, releases ...[3]string) map[string]any {
	var rels []map[string]any
	for _, r := range releases { // id, title, status
		rels = append(rels, map[string]any{"id": r[0], "title": r[1], "status": r[2], "release-group": map[string]any{"id": "rg-" + r[0]}})
	}
	return map[string]any{"id": id, "score": score, "title": title, "length": length,
		"artist-credit": []map[string]any{{"name": artistName, "joinphrase": "", "artist": map[string]any{"id": artistID}}},
		"releases":      rels}
}

func newFakeMB(t *testing.T, answer func(query string) []map[string]any, lookup map[string]map[string]any) *fakeMB {
	f := &fakeMB{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failFirst > 0 {
			f.failFirst--
			w.WriteHeader(503)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/ws/2/recording/") {
			f.queries = append(f.queries, "LOOKUP "+strings.TrimPrefix(r.URL.Path, "/ws/2/recording/"))
			if v, ok := lookup[strings.TrimPrefix(r.URL.Path, "/ws/2/recording/")]; ok {
				json.NewEncoder(w).Encode(v)
				return
			}
			w.WriteHeader(404)
			return
		}
		q := r.URL.Query().Get("query")
		if r.URL.Query().Get("dismax") == "true" {
			q = "DISMAX " + q
		}
		f.queries = append(f.queries, q)
		json.NewEncoder(w).Encode(map[string]any{"recordings": answer(q)})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func testResolver(t *testing.T, f *fakeMB) *MBResolver {
	_, s, _ := testAPI(t)
	m := NewMBResolver(s, f.srv.URL, "test")
	m.gap, m.retryWait = 0, 0
	return m
}

func TestResolveFeatSuffixMiss(t *testing.T) {
	// the real-world case: "(feat. gumi)" in the title, MusicBrainz knows the bare title
	f := newFakeMB(t, func(q string) []map[string]any {
		if strings.Contains(q, `recording:"地球最後の告白を" AND artist:"kemu"`) {
			return []map[string]any{rec("r1", "地球最後の告白を", 100, 200000, "a1", "kemu",
				[3]string{"rel-bootleg", "Other", "Bootleg"}, [3]string{"rel-ok", "Album", "Official"})}
		}
		return nil
	}, nil)
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "kemu", track: "地球最後の告白を（feat. gumi）", release: "Album"})
	if err != nil {
		t.Fatal(err)
	}
	if mp.RecordingMBID != "r1" || mp.ReleaseMBID != "rel-ok" || mp.ReleaseGroupMBID != "rg-rel-ok" || mp.ArtistMBIDs[0] != "a1" {
		t.Fatalf("%+v", mp)
	}
	if len(f.queries) > maxQueriesPer {
		t.Fatalf("too many requests: %d", len(f.queries))
	}
}

func TestResolveMultiArtistAndReleaseHint(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any {
		if strings.Contains(q, `artistname:"せきこみごはん"`) && strings.Contains(q, `recording:"ラストスコア"`) {
			return []map[string]any{rec("r2", "ラストスコア", 98, 0, "a2", "せきこみごはん",
				[3]string{"rel-a", "Best of", "Official"}, [3]string{"rel-b", "ラストスコア", "Official"})}
		}
		return nil
	}, nil)
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "せきこみごはん、初音ミク", track: "ラストスコア（feat. 初音ミク）", release: "ラストスコア"})
	if err != nil || mp.RecordingMBID != "r2" {
		t.Fatalf("%+v %v", mp, err)
	}
	if mp.ReleaseMBID != "rel-b" { // the release the user played wins over the first Official one
		t.Fatalf("release hint ignored: %s", mp.ReleaseMBID)
	}
}

func TestResolveUsesClientIDsFirst(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any { return nil },
		map[string]map[string]any{"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa": rec("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "T", 0, 0, "a3", "A", [3]string{"rel-1", "R", "Official"})})
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "A", track: "T", recMBID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"})
	if err != nil || mp.RecordingMBID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" || len(f.queries) != 1 {
		t.Fatalf("%+v %v queries=%v", mp, err, f.queries)
	}
	// an MBID MusicBrainz does not know falls through to searching
	f.queries = nil
	_, err = m.resolve(context.Background(), rjob{artist: "A", track: "T", recMBID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"})
	if err != nil || len(f.queries) < 2 || !strings.HasPrefix(f.queries[0], "LOOKUP") {
		t.Fatalf("queries=%v err=%v", f.queries, err)
	}
}

func TestResolveISRC(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any {
		if q == "isrc:JPPC01234567" {
			return []map[string]any{rec("r9", "Totally Different Title", 100, 0, "a9", "X", [3]string{"rel-9", "R", "Official"})}
		}
		return nil
	}, nil)
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "X", track: "Some Title", isrc: "JPPC01234567"})
	if err != nil || mp.RecordingMBID != "r9" || len(f.queries) != 1 {
		t.Fatalf("%+v %v %v", mp, err, f.queries)
	}
	// malformed ISRCs are not sent to MusicBrainz
	f.queries = nil
	m.resolve(context.Background(), rjob{artist: "X", track: "T", isrc: "bad isrc:*"})
	for _, q := range f.queries {
		if strings.HasPrefix(q, "isrc:") {
			t.Fatalf("sent %q", q)
		}
	}
}

func TestLooseSearchNeedsMatchingTitle(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any {
		if strings.HasPrefix(q, "DISMAX") { // a loose hit with a high score but another song
			return []map[string]any{rec("wrong", "Completely Different Song", 100, 0, "a", "A")}
		}
		return nil
	}, nil)
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "A", track: "Obscure Doujin Track"})
	if err != nil || mp.RecordingMBID != "" {
		t.Fatalf("must stay a miss: %+v %v", mp, err)
	}
	if len(f.queries) > maxQueriesPer {
		t.Fatalf("%d requests for one miss", len(f.queries))
	}
}

func TestLowScoreIsRejected(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any { return []map[string]any{rec("r", "T", 60, 0, "a", "A")} }, nil)
	m := testResolver(t, f)
	if mp, _ := m.resolve(context.Background(), rjob{artist: "A", track: "T"}); mp.RecordingMBID != "" {
		t.Fatalf("%+v", mp)
	}
}

func TestServerErrorIsAnErrorNotAMiss(t *testing.T) {
	f := newFakeMB(t, nil, nil)
	f.status = 503
	m := testResolver(t, f)
	if _, err := m.resolve(context.Background(), rjob{artist: "A", track: "T"}); err == nil {
		t.Fatal("a 503 must not be cached as 'no match'")
	}
}

func TestDrainResolvesAndShares(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any {
		if strings.Contains(q, `recording:"Amore" AND artist:"ReoNa"`) {
			return []map[string]any{rec("rA", "Amore", 100, 0, "aR", "ReoNa", [3]string{"relA", "Amore", "Official"})}
		}
		return nil
	}, nil)
	m := testResolver(t, f)
	m.store.CreateUser("u", "t", 1)
	m.store.CreateUser("v", "t2", 1)
	u, _ := m.store.UserByName("u")
	v, _ := m.store.UserByName("v")
	ls := func() []Listen {
		return []Listen{{ListenedAt: 1700000000, TrackName: "Amore", ArtistName: "ReoNa", Release: "Amore", Meta: []byte(`{}`)}}
	}
	m.store.InsertListens(u.ID, ls(), 1, 0)
	m.store.InsertListens(v.ID, ls(), 1, 0)
	m.drain(context.Background())
	var mapped, unresolved int
	m.store.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping LIKE '%rA%'`).Scan(&mapped)
	m.store.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping IS NULL`).Scan(&unresolved)
	if mapped != 2 || unresolved != 0 {
		t.Fatalf("mapped=%d unresolved=%d", mapped, unresolved)
	}
	if len(f.queries) != 1 {
		t.Fatalf("the second user's identical listen should come from the cache, got %v", f.queries)
	}
}

func TestRetryAndUpgrade(t *testing.T) {
	_, s, _ := testAPI(t)
	s.CreateUser("u", "t", 1)
	u, _ := s.UserByName("u")
	mk := func(i int, mapping any, mappedAt any) {
		s.db.Exec(`INSERT INTO listens(user_id,listened_at,inserted_at,track_name,artist_name,meta,mapping,mapped_at) VALUES(?,?,?,?,?,?,?,?)`,
			u.ID, 1700000000+i, 1, "T", "A", "{}", mapping, mappedAt)
	}
	now := time.Now().Unix()
	mk(1, "{}", now)                                // fresh miss
	mk(2, "{}", now-40*24*3600)                     // old miss
	mk(3, "{}", nil)                                // miss from before mapped_at existed
	mk(4, `{"recording_mbid":"x"}`, now-90*24*3600) // a hit is never touched
	n, err := s.RequeueOldMisses(now-30*24*3600, 100)
	if err != nil || n != 2 {
		t.Fatalf("requeued %d %v", n, err)
	}
	var hits int
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping LIKE '%recording_mbid%'`).Scan(&hits)
	if hits != 1 {
		t.Fatal("a hit was re-queued")
	}

	// the version upgrade re-opens every remaining miss exactly once
	s.db.Exec(`INSERT INTO mb_cache(key,result,fetched) VALUES('k','{}',1),('h','{"recording_mbid":"x"}',1)`)
	if err := s.ResolverUpgrade(resolverVersion); err != nil {
		t.Fatal(err)
	}
	var misses, cacheMiss, cacheHit int
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping='{}'`).Scan(&misses)
	s.db.QueryRow(`SELECT COUNT(*) FROM mb_cache WHERE result='{}'`).Scan(&cacheMiss)
	s.db.QueryRow(`SELECT COUNT(*) FROM mb_cache WHERE result<>'{}'`).Scan(&cacheHit)
	if misses != 0 || cacheMiss != 0 || cacheHit != 1 {
		t.Fatalf("misses=%d cacheMiss=%d cacheHit=%d", misses, cacheMiss, cacheHit)
	}
	s.db.Exec(`UPDATE listens SET mapping='{}' WHERE id=(SELECT MIN(id) FROM listens)`)
	s.ResolverUpgrade(resolverVersion) // already at this version: must not run again
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping='{}'`).Scan(&misses)
	if misses != 1 {
		t.Fatal("upgrade ran twice")
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	m := &MBResolver{}
	var got []time.Duration
	for i := 0; i < 7; i++ {
		got = append(got, m.nextBackoff())
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("step %d: %v want %v", i, got[i], want[i])
		}
	}
}

func TestTransientThrottlingIsRetriedQuickly(t *testing.T) {
	f := newFakeMB(t, func(q string) []map[string]any {
		return []map[string]any{rec("r1", "T", 100, 0, "a1", "A", [3]string{"rel", "R", "Official"})}
	}, nil)
	f.failFirst = 3 // three 503s in a row, then fine
	m := testResolver(t, f)
	mp, err := m.resolve(context.Background(), rjob{artist: "A", track: "T"})
	if err != nil || mp.RecordingMBID != "r1" {
		t.Fatalf("should recover within one resolve: %+v %v", mp, err)
	}
	f.failFirst = 4 // a longer outage is reported so the caller can back off
	if _, err := m.resolve(context.Background(), rjob{artist: "A", track: "T2"}); err == nil {
		t.Fatal("persistent 503 must surface as an error")
	}
}
