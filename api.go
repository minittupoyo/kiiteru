package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits copied from ListenBrainz (listenbrainz.webserver.views.api_tools).
const (
	maxListenSize       = 10240
	maxListensPerReq    = 1000
	maxPayloadSize      = maxListenSize * maxListensPerReq
	maxItemsPerGet      = 1000
	defaultItemsPerGet  = 25
	listenMinimumTS     = 1033430400
	maxDurationS        = 2073600
	maxDurationMS       = 2073600000
	defaultPlayingNowTT = 30 * time.Minute
)

type API struct {
	store          *Store
	mb             *MBResolver
	login          *Login
	lim            Limits
	dataDir        string // where uploads are staged (next to the database)
	imp            importState
	maxImportBytes int64

	mu  sync.Mutex
	now map[int64]playingNow
}

type playingNow struct {
	meta    json.RawMessage
	expires time.Time
}

func NewAPI(s *Store, mb *MBResolver) *API {
	return &API{store: s, mb: mb, now: map[int64]playingNow{}, lim: Limits{DailyListens: 20000, MBQueuePerUser: 500}, dataDir: os.TempDir(), maxImportBytes: 100 << 20}
}

func (a *API) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /1/submit-listens", a.submit)
	mux.HandleFunc("GET /1/validate-token", a.validateToken)
	mux.HandleFunc("GET /1/user/{user}/listens", a.listens)
	mux.HandleFunc("GET /1/user/{user}/listen-count", a.listenCount)
	mux.HandleFunc("GET /1/user/{user}/playing-now", a.playingNow)
	mux.HandleFunc("POST /1/delete-listen", a.deleteListen)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	if a.login != nil {
		a.login.mount(mux)
	}
	a.mountImport(mux)
	a.mountWeb(mux)
	return limitMW(mux)
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"code": code, "error": msg})
}

func (a *API) auth(w http.ResponseWriter, r *http.Request) *User {
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Token ")
	if !ok || tok == "" {
		apiErr(w, 401, "You need to provide an Authorization header.")
		return nil
	}
	u, err := a.store.UserByToken(strings.TrimSpace(tok))
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return nil
	}
	if u == nil {
		apiErr(w, 401, "Invalid authorization token.")
		return nil
	}
	return u
}

func msidFor(id int64) string {
	h := sha256.Sum256([]byte("kiiteru-msid:" + strconv.FormatInt(id, 10)))
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func newToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- POST /1/submit-listens ----

type submitReq struct {
	ListenType string `json:"listen_type"`
	Payload    []struct {
		ListenedAt    *json.Number    `json:"listened_at"`
		TrackMetadata json.RawMessage `json:"track_metadata"`
	} `json:"payload"`
}

func (a *API) submit(w http.ResponseWriter, r *http.Request) {
	u := a.auth(w, r)
	if u == nil {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayloadSize+1))
	if err != nil {
		apiErr(w, 400, "Payload too large or unreadable.")
		return
	}
	var req submitReq
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		apiErr(w, 400, "Cannot parse JSON document: "+err.Error())
		return
	}
	switch req.ListenType {
	case "single", "playing_now", "import":
	case "":
		apiErr(w, 400, "JSON document does not contain required listen_type.")
		return
	default:
		apiErr(w, 400, "JSON document contains invalid listen_type.")
		return
	}
	n := len(req.Payload)
	if n == 0 {
		apiErr(w, 400, "JSON document does not contain any listens")
		return
	}
	if req.ListenType != "import" && n != 1 {
		apiErr(w, 400, "JSON document contains more than one listen for a single/playing_now.")
		return
	}
	if n > maxListensPerReq {
		apiErr(w, 400, "Too many listens in one request.")
		return
	}

	now := time.Now()
	listens := make([]Listen, 0, n)
	for i, p := range req.Payload {
		if len(p.TrackMetadata) == 0 {
			apiErr(w, 400, "JSON document does not contain track_metadata.")
			return
		}
		if len(p.TrackMetadata) > maxListenSize {
			apiErr(w, 400, "Listen size exceeds the maximum of 10240 bytes.")
			return
		}
		var tm struct {
			ArtistName     string         `json:"artist_name"`
			TrackName      string         `json:"track_name"`
			ReleaseName    *string        `json:"release_name"`
			AdditionalInfo map[string]any `json:"additional_info"`
		}
		if err := json.Unmarshal(p.TrackMetadata, &tm); err != nil {
			apiErr(w, 400, "artist_name, track_name and release_name must be strings.")
			return
		}
		tm.ArtistName, tm.TrackName = strings.TrimSpace(tm.ArtistName), strings.TrimSpace(tm.TrackName)
		if tm.ArtistName == "" {
			apiErr(w, 400, "JSON document does not contain required track_metadata.artist_name.")
			return
		}
		if tm.TrackName == "" {
			apiErr(w, 400, "JSON document does not contain required track_metadata.track_name.")
			return
		}
		var durMS int64
		if v, ok := tm.AdditionalInfo["duration_ms"].(json.Number); ok {
			durMS, _ = v.Int64()
		} else if v, ok := tm.AdditionalInfo["duration"].(json.Number); ok {
			s, _ := v.Int64()
			durMS = s * 1000
		}
		if durMS < 0 || durMS > maxDurationMS {
			apiErr(w, 400, "Value for duration/duration_ms is out of range.")
			return
		}

		if req.ListenType == "playing_now" {
			if p.ListenedAt != nil {
				apiErr(w, 400, "JSON document is not allowed to contain listened_at timestamps for playing_now.")
				return
			}
			ttl := defaultPlayingNowTT
			if durMS > 0 {
				ttl = time.Duration(durMS) * time.Millisecond
			}
			a.mu.Lock()
			a.now[u.ID] = playingNow{p.TrackMetadata, now.Add(ttl)}
			a.mu.Unlock()
			a.queueNowPlaying(p.TrackMetadata, durMS)
			writeJSON(w, 200, map[string]any{"status": "ok"})
			return
		}

		if p.ListenedAt == nil {
			apiErr(w, 400, fmt.Sprintf("JSON document does not contain required listened_at (payload[%d]).", i))
			return
		}
		ts, err := p.ListenedAt.Int64()
		if err != nil {
			apiErr(w, 400, "Value for listened_at is invalid.")
			return
		}
		if ts < listenMinimumTS {
			apiErr(w, 400, "Value for listened_at is too low.")
			return
		}
		if ts > now.Add(24*time.Hour).Unix() {
			apiErr(w, 400, "Value for listened_at is too high (in the future).")
			return
		}
		l := Listen{ListenedAt: ts, TrackName: tm.TrackName, ArtistName: tm.ArtistName, DurationMS: durMS, Meta: p.TrackMetadata}
		if tm.ReleaseName != nil {
			l.Release = *tm.ReleaseName
		}
		listens = append(listens, l)
	}

	if a.lim.DailyListens > 0 {
		done, err := a.store.CountSince(u.ID, now.Add(-24*time.Hour).Unix())
		if err != nil {
			apiErr(w, 500, "Failed to save listens.")
			return
		}
		if done+int64(len(listens)) > int64(a.lim.DailyListens) {
			tooMany(w, time.Hour, fmt.Sprintf("Daily limit of %d listens reached. Try again later.", a.lim.DailyListens))
			return
		}
	}
	if _, err := a.store.InsertListens(u.ID, listens, now.Unix(), a.lim.MBQueuePerUser); err != nil {
		apiErr(w, 500, "Failed to save listens.")
		return
	}
	a.mb.Kick()
	writeJSON(w, 200, map[string]any{"status": "ok"})
}

// ---- GET endpoints ----

func (a *API) validateToken(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.URL.Query().Get("token"), "Token ")
	if tok == "" {
		tok = strings.TrimPrefix(r.Header.Get("Authorization"), "Token ")
	}
	if tok == "" {
		apiErr(w, 400, "You need to provide an Authorization header.")
		return
	}
	u, err := a.store.UserByToken(tok)
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return
	}
	if u == nil {
		writeJSON(w, 200, map[string]any{"code": 200, "message": "Token invalid.", "valid": false})
		return
	}
	writeJSON(w, 200, map[string]any{"code": 200, "message": "Token valid.", "valid": true, "user_name": u.Name})
}

func (a *API) userOr404(w http.ResponseWriter, r *http.Request) *User {
	name := r.PathValue("user")
	u, err := a.store.UserByName(name)
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return nil
	}
	if u == nil {
		apiErr(w, 404, "Cannot find user: "+name)
		return nil
	}
	return u
}

func renderListen(user string, id, listenedAt, insertedAt int64, meta, mapping, artwork string) map[string]any {
	var tm map[string]any
	json.Unmarshal([]byte(meta), &tm)
	if mapping != "" && mapping != "{}" {
		var mp any
		if json.Unmarshal([]byte(mapping), &mp) == nil {
			tm["mbid_mapping"] = mp
		}
	}
	out := map[string]any{
		"user_name":      user,
		"track_metadata": tm,
	}
	if id != 0 {
		out["recording_msid"] = msidFor(id)
		out["listened_at"] = listenedAt
		out["inserted_at"] = insertedAt
	}
	if artwork != "" { // cover from a non-MusicBrainz source, for tracks MusicBrainz does not have
		out["artwork_url"] = artwork
	}
	return out
}

func (a *API) listens(w http.ResponseWriter, r *http.Request) {
	u := a.userOr404(w, r)
	if u == nil {
		return
	}
	q := r.URL.Query()
	maxTS, e1 := optInt(q.Get("max_ts"))
	minTS, e2 := optInt(q.Get("min_ts"))
	count, e3 := optInt(q.Get("count"))
	if e1 != nil || e2 != nil || e3 != nil || maxTS < 0 || minTS < 0 || count < 0 {
		apiErr(w, 400, "Invalid integer parameter.")
		return
	}
	if maxTS > 0 && minTS > 0 {
		apiErr(w, 400, "You may only specify max_ts or min_ts, not both.")
		return
	}
	if count == 0 {
		count = defaultItemsPerGet
	}
	if count > maxItemsPerGet {
		count = maxItemsPerGet
	}
	rows, err := a.store.ListListens(u.ID, maxTS, minTS, int(count))
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return
	}
	list := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		list = append(list, renderListen(u.Name, r.ID, r.ListenedAt, r.InsertedAt, r.Meta, r.Mapping.String, r.Artwork.String))
	}
	p := map[string]any{"count": len(list), "listens": list, "user_id": u.Name}
	if len(rows) > 0 {
		p["latest_listen_ts"] = rows[0].ListenedAt
		p["oldest_listen_ts"] = rows[len(rows)-1].ListenedAt
	}
	writeJSON(w, 200, map[string]any{"payload": p})
}

func (a *API) listenCount(w http.ResponseWriter, r *http.Request) {
	u := a.userOr404(w, r)
	if u == nil {
		return
	}
	n, err := a.store.CountListens(u.ID)
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return
	}
	writeJSON(w, 200, map[string]any{"payload": map[string]any{"count": n}})
}

func (a *API) playingNow(w http.ResponseWriter, r *http.Request) {
	u := a.userOr404(w, r)
	if u == nil {
		return
	}
	list := []map[string]any{}
	a.mu.Lock()
	pn, ok := a.now[u.ID]
	if ok && time.Now().After(pn.expires) {
		delete(a.now, u.ID)
		ok = false
	}
	a.mu.Unlock()
	if ok {
		mapping := ""
		if j, ok := nowJob(pn.meta, 0); ok {
			mapping = a.mb.CachedMapping(j.artist, j.track, j.release)
		}
		list = append(list, renderListen(u.Name, 0, 0, 0, string(pn.meta), mapping, ""))
	}
	writeJSON(w, 200, map[string]any{"payload": map[string]any{
		"count": len(list), "listens": list, "playing_now": true, "user_id": u.Name}})
}

func (a *API) deleteListen(w http.ResponseWriter, r *http.Request) {
	u := a.auth(w, r)
	if u == nil {
		return
	}
	var req struct {
		ListenedAt    int64  `json:"listened_at"`
		RecordingMSID string `json:"recording_msid"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.ListenedAt == 0 || req.RecordingMSID == "" {
		apiErr(w, 400, "Invalid JSON: listened_at and recording_msid are required.")
		return
	}
	ok, err := a.store.DeleteListen(u.ID, req.ListenedAt, req.RecordingMSID)
	if err != nil {
		apiErr(w, 500, "An error occurred while processing your request.")
		return
	}
	if !ok {
		apiErr(w, 404, "Cannot find the listen.")
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok"})
}

func optInt(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	return strconv.ParseInt(s, 10, 64)
}

// nowJob extracts what the resolver needs from a track_metadata document.
func nowJob(meta any, durMS int64) (rjob, bool) {
	b, err := json.Marshal(meta)
	if err != nil {
		return rjob{}, false
	}
	var tm struct {
		Artist  string `json:"artist_name"`
		Track   string `json:"track_name"`
		Release string `json:"release_name"`
		AI      struct {
			RecordingMBID string `json:"recording_mbid"`
			ISRC          string `json:"isrc"`
		} `json:"additional_info"`
	}
	if json.Unmarshal(b, &tm) != nil || tm.Artist == "" || tm.Track == "" {
		return rjob{}, false
	}
	return rjob{artist: tm.Artist, track: tm.Track, release: tm.Release, durMS: durMS,
		recMBID: tm.AI.RecordingMBID, isrc: strings.ToUpper(strings.TrimSpace(tm.AI.ISRC))}, true
}

func (a *API) queueNowPlaying(meta any, durMS int64) {
	if a.mb == nil {
		return
	}
	if j, ok := nowJob(meta, durMS); ok {
		a.mb.QueueNow(j)
	}
}
