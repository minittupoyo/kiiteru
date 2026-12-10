package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func importAPI(t *testing.T) (*API, *Store, http.Handler, *http.Cookie, int64) {
	t.Helper()
	a, s, _ := testAPI(t)
	a.dataDir = t.TempDir()
	l, err := NewLogin(s, "id", "secret", "https://example.test", false)
	if err != nil {
		t.Fatal(err)
	}
	a.login = l
	s.CreateUser("alice", "tok", 1)
	u, _ := s.UserByName("alice")
	return a, s, a.Routes(), sessionFor(l, u.ID), u.ID
}

func upload(h http.Handler, c *http.Cookie, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/import", bytes.NewReader(body))
	r.Header.Set("Origin", "https://example.test")
	r.AddCookie(c)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func waitDone(t *testing.T, h http.Handler, c *http.Cookie) string {
	t.Helper()
	for i := 0; i < 200; i++ {
		r := httptest.NewRequest("GET", "/api/import", nil)
		r.AddCookie(c)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), `"running"`) {
			return w.Body.String()
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("import did not finish")
	return ""
}

const lbLine = `{"inserted_at":1700000100,"listened_at":%d,"recording_msid":"x","track_metadata":{"artist_name":"ReoNa","track_name":"%s","release_name":"Amore","additional_info":{"duration_ms":200000,"submission_client":"c"},"mbid_mapping":{"recording_mbid":"2ac3662a-2d98-44b2-a303-7d752ed00834","release_mbid":"c2a949c2-92a1-4724-a852-5c6439c79c38","artist_mbids":["4da158cc-4d03-48d6-aefc-6726e4f9a149"]}}}`

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(content))
	}
	zw.Close()
	return buf.Bytes()
}

func TestImportZip(t *testing.T) {
	_, s, h, c, uid := importAPI(t)
	jan := fmt.Sprintf(lbLine, 1700000000, "A") + "\n" + fmt.Sprintf(lbLine, 1700000100, "B") + "\n" +
		"not json\n" +
		`{"listened_at":1700000200,"track_metadata":{"artist_name":"","track_name":"x"}}` + "\n" + // no artist
		`{"listened_at":5,"track_metadata":{"artist_name":"a","track_name":"old"}}` + "\n" + // too old
		`{"track_metadata":{"artist_name":"a","track_name":"nots"}}` + "\n" // no timestamp
	feb := fmt.Sprintf(lbLine, 1700000300, "C") + "\n" +
		`{"listened_at":1700000400,"track_metadata":{"artist_name":"X","track_name":"D","additional_info":{"recording_mbid":"11111111-1111-1111-1111-111111111111"}}}` + "\n"
	z := makeZip(t, map[string]string{
		"user.json": `{"user_id":1,"user_name":"x"}`, "feedback.jsonl": `{"x":1}`,
		"listens/2023/1.jsonl": jan, "listens/2023/2.jsonl": feb,
	})

	if w := upload(h, c, z); w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	res := waitDone(t, h, c)
	if !strings.Contains(res, `"done"`) || !strings.Contains(res, `"added":4`) || !strings.Contains(res, `"skipped":4`) {
		t.Fatalf("result: %s", res)
	}
	if n, _ := s.CountListens(uid); n != 4 {
		t.Fatalf("stored %d", n)
	}

	// MBIDs from the export are reused, nothing is queued for MusicBrainz lookups
	var queued int
	s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE mapping IS NULL`).Scan(&queued)
	if queued != 0 {
		t.Fatalf("%d listens still waiting for MusicBrainz", queued)
	}
	rows, _ := s.ListListens(uid, 0, 0, 10)
	got := map[string]bool{}
	for _, r := range rows {
		got[r.Mapping.String] = true
		if strings.Contains(r.Meta, "mbid_mapping") {
			t.Fatalf("mbid_mapping must not be stored twice: %s", r.Meta)
		}
	}
	if len(rows) != 4 || !strings.Contains(strings.Join(keys(got), ""), "2ac3662a-2d98-44b2-a303-7d752ed00834") || !strings.Contains(strings.Join(keys(got), ""), "11111111-1111-1111-1111-111111111111") {
		t.Fatalf("mappings: %v", got)
	}

	// importing the same file again adds nothing
	upload(h, c, z)
	res = waitDone(t, h, c)
	if !strings.Contains(res, `"added":0`) {
		t.Fatalf("re-import: %s", res)
	}
	if n, _ := s.CountListens(uid); n != 4 {
		t.Fatalf("duplicates stored: %d", n)
	}
}

func keys(m map[string]bool) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestImportPlainJSONL(t *testing.T) {
	_, s, h, c, uid := importAPI(t)
	body := fmt.Sprintf(lbLine, 1700000000, "A") + "\n" + fmt.Sprintf(lbLine, 1700000001, "B")
	upload(h, c, []byte(body))
	if res := waitDone(t, h, c); !strings.Contains(res, `"added":2`) {
		t.Fatalf("%s", res)
	}
	if n, _ := s.CountListens(uid); n != 2 {
		t.Fatalf("stored %d", n)
	}
}

func TestImportRejectsBadInput(t *testing.T) {
	_, _, h, c, _ := importAPI(t)
	// a ZIP without listens/*.jsonl
	upload(h, c, makeZip(t, map[string]string{"readme.txt": "hi"}))
	if res := waitDone(t, h, c); !strings.Contains(res, `"error"`) || !strings.Contains(res, "ListenBrainz export") {
		t.Fatalf("%s", res)
	}
	// truncated ZIP
	z := makeZip(t, map[string]string{"listens/2023/1.jsonl": "x"})
	upload(h, c, z[:len(z)-10])
	if res := waitDone(t, h, c); !strings.Contains(res, `"error"`) {
		t.Fatalf("%s", res)
	}
	// not signed in / forged origin
	r := httptest.NewRequest("POST", "/api/import", strings.NewReader("x"))
	r.Header.Set("Origin", "https://example.test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("anon: %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/api/import", strings.NewReader("x"))
	r.Header.Set("Origin", "https://evil.test")
	r.AddCookie(c)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("csrf: %d", w.Code)
	}
}

func TestImportSizeLimit(t *testing.T) {
	a, _, h, c, _ := importAPI(t)
	a.maxImportBytes = 100
	if w := upload(h, c, bytes.Repeat([]byte("x"), 1000)); w.Code != 413 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// the slot is released again after a rejected upload
	a.maxImportBytes = 1 << 20
	if w := upload(h, c, []byte(fmt.Sprintf(lbLine, 1700000000, "A"))); w.Code != 202 {
		t.Fatalf("after reject: %d", w.Code)
	}
	waitDone(t, h, c)
}

// The real export writes timestamps (and durations) as floats.
func TestImportFloatTimestamps(t *testing.T) {
	_, s, h, c, uid := importAPI(t)
	line := `{"inserted_at":1700000100.0,"listened_at":1700000000.0,"recording_msid":"x","track_metadata":{"artist_name":"A","track_name":"T","additional_info":{"duration_ms":200000.0}}}`
	upload(h, c, []byte(line))
	if res := waitDone(t, h, c); !strings.Contains(res, `"added":1`) || !strings.Contains(res, `"skipped":0`) {
		t.Fatalf("%s", res)
	}
	rows, _ := s.ListListens(uid, 0, 0, 5)
	if len(rows) != 1 || rows[0].ListenedAt != 1700000000 {
		t.Fatalf("%+v", rows)
	}
	var dur int64
	s.db.QueryRow(`SELECT duration_ms FROM listens WHERE user_id=?`, uid).Scan(&dur)
	if dur != 200000 {
		t.Fatalf("duration %d", dur)
	}
}
