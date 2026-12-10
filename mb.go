package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	resolverVersion = 3 // bump to re-resolve earlier misses with a better matcher
	missRetryAfter  = 30 * 24 * time.Hour
	maxQueriesPer   = 5 // text searches per track
)

// Mapping mirrors ListenBrainz's "mbid_mapping" object.
type Mapping struct {
	RecordingMBID    string   `json:"recording_mbid,omitempty"`
	RecordingName    string   `json:"recording_name,omitempty"`
	ReleaseMBID      string   `json:"release_mbid,omitempty"`
	ReleaseGroupMBID string   `json:"release_group_mbid,omitempty"`
	CAAID            int64    `json:"caa_id,omitempty"`
	CAAReleaseMBID   string   `json:"caa_release_mbid,omitempty"`
	ArtistMBIDs      []string `json:"artist_mbids,omitempty"`
	Artists          []MapArt `json:"artists,omitempty"`
}
type MapArt struct {
	ArtistMBID       string `json:"artist_mbid"`
	ArtistCreditName string `json:"artist_credit_name"`
	JoinPhrase       string `json:"join_phrase"`
}

// MBResolver resolves listens to MBIDs in the background so that submit-listens
// never waits on the network. MusicBrainz allows 1 req/s, enforced in get().
type MBResolver struct {
	store *Store
	hc    *http.Client
	base  string
	ua    string
	wake  chan struct{}
	art   *artworkFinder
	gap   time.Duration
	next  time.Time

	// ListenBrainz metadata lookup (optional; needs LB_TOKEN)
	lbToken string
	lbBase  string
	lbOff   bool      // token rejected: stop asking until restart
	lbPause time.Time // rate limited or failing: skip until then
	lbNext  time.Time

	nowMu   sync.Mutex
	nowJobs []rjob // "playing now" tracks wanting a mapping (not stored as listens)

	retryWait time.Duration // pause between quick retries of a throttled request
	backoff   time.Duration // grows while MusicBrainz throttles us, resets on success
}

func NewMBResolver(s *Store, base, ua string) *MBResolver {
	return &MBResolver{store: s, base: base, ua: ua,
		hc:   &http.Client{Timeout: 15 * time.Second},
		wake: make(chan struct{}, 1),
		gap:  1100 * time.Millisecond, retryWait: 3 * time.Second,
		lbBase: "https://api.listenbrainz.org"}
}

func (m *MBResolver) Kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func cacheKey(artist, track, release string) string {
	l := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	return l(artist) + "\x00" + l(track) + "\x00" + l(release)
}

func (m *MBResolver) Run(ctx context.Context) {
	if err := m.store.ResolverUpgrade(resolverVersion); err != nil {
		log.Println("mb: upgrade:", err)
	}
	tick := time.NewTicker(time.Minute) // also sweeps leftovers after restart
	defer tick.Stop()
	var lastSweep time.Time
	for {
		if time.Since(lastSweep) > 6*time.Hour {
			lastSweep = time.Now()
			// give old misses another chance: MusicBrainz and this matcher both improve
			if n, err := m.store.RequeueOldMisses(time.Now().Add(-missRetryAfter).Unix(), 200); err != nil {
				log.Println("mb: requeue:", err)
			} else if n > 0 {
				log.Printf("mb: re-queued %d old misses", n)
			}
		}
		m.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-tick.C:
		}
	}
}

type rjob struct {
	id            int64
	artist, track string
	release       string
	durMS         int64
	recMBID, isrc string
}

// QueueNow asks for a mapping of a playing-now track; it lands in the cache, where
// the playing-now endpoint picks it up. Already-cached tracks are skipped.
func (m *MBResolver) QueueNow(j rjob) {
	if _, hit := m.cached(cacheKey(j.artist, j.track, j.release)); hit {
		return
	}
	m.nowMu.Lock()
	if len(m.nowJobs) < 20 {
		m.nowJobs = append(m.nowJobs, j)
	}
	m.nowMu.Unlock()
	m.Kick()
}

// CachedMapping returns the stored mapping JSON for a track, "" if none or a miss.
func (m *MBResolver) CachedMapping(artist, track, release string) string {
	if r, hit := m.cached(cacheKey(artist, track, release)); hit && r != "{}" {
		return r
	}
	return ""
}

func (m *MBResolver) drainNow(ctx context.Context) {
	for ctx.Err() == nil {
		m.nowMu.Lock()
		if len(m.nowJobs) == 0 {
			m.nowMu.Unlock()
			return
		}
		j := m.nowJobs[len(m.nowJobs)-1] // newest first
		m.nowJobs = m.nowJobs[:len(m.nowJobs)-1]
		m.nowMu.Unlock()
		key := cacheKey(j.artist, j.track, j.release)
		if _, hit := m.cached(key); hit {
			continue
		}
		mp, err := m.resolve(ctx, j)
		if err != nil {
			return // transient: the track is probably gone by the time we could retry
		}
		b, _ := json.Marshal(mp)
		m.store.db.Exec(`INSERT OR REPLACE INTO mb_cache(key,result,fetched) VALUES(?,?,?)`, key, string(b), time.Now().Unix())
	}
}

func (m *MBResolver) drain(ctx context.Context) {
	m.drainNow(ctx)
	for ctx.Err() == nil {
		// One listen per user per round, newest first (recent plays are the ones people look at),
		// so a flood from one user cannot starve the others.
		rows, err := m.store.db.Query(`SELECT id,artist_name,track_name,COALESCE(release_name,''),COALESCE(duration_ms,0),meta FROM listens
			WHERE id IN (SELECT MAX(id) FROM listens WHERE mapping IS NULL GROUP BY user_id) ORDER BY id LIMIT 50`)
		if err != nil {
			log.Println("mb: query:", err)
			return
		}
		var jobs []rjob
		for rows.Next() {
			var j rjob
			var meta string
			rows.Scan(&j.id, &j.artist, &j.track, &j.release, &j.durMS, &meta)
			var tm struct {
				AI struct {
					RecordingMBID string `json:"recording_mbid"`
					ISRC          string `json:"isrc"`
				} `json:"additional_info"`
			}
			if json.Unmarshal([]byte(meta), &tm) == nil {
				j.recMBID, j.isrc = tm.AI.RecordingMBID, strings.ToUpper(strings.TrimSpace(tm.AI.ISRC))
			}
			jobs = append(jobs, j)
		}
		rows.Close()
		if len(jobs) == 0 {
			return
		}
		for _, j := range jobs {
			key := cacheKey(j.artist, j.track, j.release)
			res, hit := m.cached(key)
			if !hit {
				mp, err := m.resolve(ctx, j)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					wait := m.nextBackoff()
					log.Printf("mb: resolve: %v; retrying in %v", err, wait)
					select { // back off on 503/network errors, retry later
					case <-ctx.Done():
					case <-time.After(wait):
					}
					return
				}
				m.backoff = 0
				b, _ := json.Marshal(mp) // empty Mapping => "{}" = confirmed miss
				res = string(b)
				m.store.db.Exec(`INSERT OR REPLACE INTO mb_cache(key,result,fetched) VALUES(?,?,?)`, key, res, time.Now().Unix())
			}
			// Apply to every listen with the same artist+track+release, not just this one.
			m.store.db.Exec(`UPDATE listens SET mapping=?, mapped_at=? WHERE mapping IS NULL
				AND lower(artist_name)=lower(?) AND lower(track_name)=lower(?) AND COALESCE(lower(release_name),'')=lower(?)`,
				res, time.Now().Unix(), j.artist, j.track, j.release)
		}
	}
}

// nextBackoff doubles the wait after each consecutive failure: 30s, 1m, 2m ... 10m.
func (m *MBResolver) nextBackoff() time.Duration {
	if m.backoff == 0 {
		m.backoff = 30 * time.Second
	} else if m.backoff < 10*time.Minute {
		m.backoff *= 2
	}
	if m.backoff > 10*time.Minute {
		m.backoff = 10 * time.Minute
	}
	return m.backoff
}

func (m *MBResolver) cached(key string) (string, bool) {
	var r string
	var fetched int64
	if err := m.store.db.QueryRow(`SELECT result,fetched FROM mb_cache WHERE key=?`, key).Scan(&r, &fetched); err != nil {
		return "", false
	}
	if r == "{}" && time.Since(time.Unix(fetched, 0)) > missRetryAfter {
		return "", false // an old miss is worth trying again
	}
	return r, true
}

// ---- HTTP ----

// get performs one rate-limited request. 404 and 400 are reported as a status,
// not an error. 503/429 are retried a few times with short pauses (MusicBrainz
// throttles a fraction of requests when it is busy); if they persist, an error
// is returned so the caller backs off for longer.
func (m *MBResolver) get(ctx context.Context, u string) ([]byte, int, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-time.After(time.Duration(attempt) * m.retryWait):
			}
		}
		if d := time.Until(m.next); d > 0 {
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-time.After(d):
			}
		}
		m.next = time.Now().Add(m.gap)
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		req.Header.Set("User-Agent", m.ua)
		req.Header.Set("Accept", "application/json")
		resp, err := m.hc.Do(req)
		if err != nil {
			return nil, 0, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 404 || resp.StatusCode == 400:
			return nil, resp.StatusCode, nil
		case resp.StatusCode == 200:
			return body, 200, nil
		case resp.StatusCode == 503 || resp.StatusCode == 429:
			// X-RateLimit-Zone "global" means MusicBrainz as a whole is busy, not that we are too fast
			lastErr = fmt.Errorf("musicbrainz: HTTP %d (zone=%q)", resp.StatusCode, resp.Header.Get("X-RateLimit-Zone"))
			continue
		default:
			return nil, resp.StatusCode, fmt.Errorf("musicbrainz: HTTP %d", resp.StatusCode)
		}
	}
	return nil, 503, lastErr
}

type mbRec struct {
	ID           string `json:"id"`
	Score        int    `json:"score"`
	Title        string `json:"title"`
	Length       int64  `json:"length"`
	ArtistCredit []struct {
		Name       string `json:"name"`
		JoinPhrase string `json:"joinphrase"`
		Artist     struct {
			ID string `json:"id"`
		} `json:"artist"`
	} `json:"artist-credit"`
	Releases []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		Status       string `json:"status"`
		ReleaseGroup struct {
			ID string `json:"id"`
		} `json:"release-group"`
	} `json:"releases"`
}

func luceneEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\/`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (m *MBResolver) search(ctx context.Context, query string, dismax bool) ([]mbRec, error) {
	u := m.base + "/ws/2/recording?fmt=json&limit=8&query=" + url.QueryEscape(query)
	if dismax {
		u += "&dismax=true"
	}
	body, status, err := m.get(ctx, u)
	if err != nil || status != 200 {
		return nil, err
	}
	var r struct {
		Recordings []mbRec `json:"recordings"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	return r.Recordings, nil
}

// byMBID looks a recording up directly when the client already sent its MBID.
func (m *MBResolver) byMBID(ctx context.Context, id string) (*mbRec, error) {
	body, status, err := m.get(ctx, m.base+"/ws/2/recording/"+url.PathEscape(id)+"?fmt=json&inc=artist-credits+releases+release-groups")
	if err != nil || status != 200 {
		return nil, err
	}
	var r mbRec
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	r.Score = 100
	return &r, nil
}

// ---- matching ----

func (m *MBResolver) resolve(ctx context.Context, j rjob) (Mapping, error) {
	titles := titleVariants(j.track)
	titleKeys := map[string]bool{foldKey(j.track): true}
	for _, t := range titles {
		titleKeys[foldKey(t)] = true
	}

	// 1. IDs the client sent: exact, no guessing.
	if UUID.MatchString(j.recMBID) {
		rec, err := m.byMBID(ctx, j.recMBID)
		if err != nil {
			return Mapping{}, err
		}
		if rec != nil {
			return buildMapping(*rec, j.release), nil
		}
	}
	if j.isrc != "" && isrcRe.MatchString(j.isrc) {
		recs, err := m.search(ctx, "isrc:"+j.isrc, false)
		if err != nil {
			return Mapping{}, err
		}
		if rec, ok := pickBest(recs, j, titleKeys, 1, false); ok { // an ISRC identifies the recording
			return buildMapping(rec, j.release), nil
		}
	}

	// 2. ListenBrainz's own matcher (fuzzy, canonical release), when a token is configured.
	if mp, ok := m.lbLookup(ctx, j, titleKeys); ok {
		return mp, nil
	}

	// 3. MusicBrainz text search, from exact to loose.
	for _, q := range buildQueries(j, titles) {
		recs, err := m.search(ctx, q.text, q.dismax)
		if err != nil {
			return Mapping{}, err
		}
		if rec, ok := pickBest(recs, j, titleKeys, 90, q.needTitle); ok {
			return buildMapping(rec, j.release), nil
		}
	}
	return Mapping{}, nil
}

type mbQuery struct {
	text      string
	dismax    bool
	needTitle bool // loose queries must return a title that matches after folding
}

func buildQueries(j rjob, titles []string) []mbQuery {
	var out []mbQuery
	seen := map[string]bool{}
	add := func(q mbQuery) {
		if len(out) < maxQueriesPer && !seen[q.text] {
			seen[q.text] = true
			out = append(out, q)
		}
	}
	phrase := func(t, a, field string) mbQuery {
		return mbQuery{text: fmt.Sprintf(`recording:"%s" AND %s:"%s"`, luceneEscape(t), field, luceneEscape(a))}
	}
	pieces := artistPieces(j.artist)
	aNorm := nfkc(j.artist)

	add(phrase(strings.TrimSpace(j.track), strings.TrimSpace(j.artist), "artist")) // what we always did
	for _, t := range titles {
		add(phrase(t, aNorm, "artist"))
		if len(pieces) > 0 && pieces[0] != aNorm {
			add(phrase(t, pieces[0], "artistname"))
		}
	}
	if len(titles) > 0 && len(pieces) > 0 { // last resort: loose text, title must still match
		add(mbQuery{text: titles[len(titles)-1] + " " + pieces[0], dismax: true, needTitle: true})
	}
	return out
}

// pickBest chooses among candidates scoring at least minScore. Ties are broken
// by title equality and by how close the length is to the listened duration.
func pickBest(recs []mbRec, j rjob, titleKeys map[string]bool, minScore int, needTitle bool) (mbRec, bool) {
	best, bestScore := -1, -1
	for i, rec := range recs {
		if rec.Score < minScore {
			continue
		}
		tm := titleKeys[foldKey(rec.Title)]
		if needTitle && !tm {
			continue
		}
		s := rec.Score * 10
		if tm {
			s += 3
		}
		if j.durMS > 0 && rec.Length > 0 {
			d := j.durMS - rec.Length
			if d < 0 {
				d = -d
			}
			if d < 3000 {
				s += 5
			}
		}
		if s > bestScore {
			best, bestScore = i, s
		}
	}
	if best < 0 {
		return mbRec{}, false
	}
	return recs[best], true
}

func buildMapping(rec mbRec, releaseHint string) Mapping {
	mp := Mapping{RecordingMBID: rec.ID, RecordingName: rec.Title}
	for _, ac := range rec.ArtistCredit {
		mp.ArtistMBIDs = append(mp.ArtistMBIDs, ac.Artist.ID)
		mp.Artists = append(mp.Artists, MapArt{ac.Artist.ID, ac.Name, ac.JoinPhrase})
	}
	// Prefer the release the user actually played, then an Official one.
	hint := foldKey(releaseHint)
	pick := -1
	rank := func(i int) int {
		r, s := rec.Releases[i], 0
		if hint != "" && foldKey(r.Title) == hint {
			s += 2
		}
		if r.Status == "Official" {
			s++
		}
		return s
	}
	for i := range rec.Releases {
		if pick < 0 || rank(i) > rank(pick) {
			pick = i
		}
	}
	if pick >= 0 {
		mp.ReleaseMBID = rec.Releases[pick].ID
		mp.ReleaseGroupMBID = rec.Releases[pick].ReleaseGroup.ID
	}
	return mp
}

var (
	UUID   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	isrcRe = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}[0-9]{7}$`)
)

// ---- ListenBrainz metadata lookup ----

type lbResult struct {
	ArtistCreditName string   `json:"artist_credit_name"`
	ArtistMBIDs      []string `json:"artist_mbids"`
	RecordingMBID    string   `json:"recording_mbid"`
	RecordingName    string   `json:"recording_name"`
	ReleaseMBID      string   `json:"release_mbid"`
	ReleaseGroupMBID string   `json:"release_group_mbid"`
	CAAID            int64    `json:"caa_id"`
	CAAReleaseMBID   string   `json:"caa_release_mbid"`
}

// lbLookup asks ListenBrainz's matcher. It never fails the resolution: any
// problem just means "no answer" and the MusicBrainz search takes over.
func (m *MBResolver) lbLookup(ctx context.Context, j rjob, titleKeys map[string]bool) (Mapping, bool) {
	if m.lbToken == "" || m.lbOff || time.Now().Before(m.lbPause) {
		return Mapping{}, false
	}
	if d := time.Until(m.lbNext); d > 0 {
		select {
		case <-ctx.Done():
			return Mapping{}, false
		case <-time.After(d):
		}
	}
	m.lbNext = time.Now().Add(250 * time.Millisecond)

	q := url.Values{"artist_name": {j.artist}, "recording_name": {j.track}}
	if j.release != "" {
		q.Set("release_name", j.release)
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", m.lbBase+"/1/metadata/lookup/?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Token "+m.lbToken)
	req.Header.Set("User-Agent", m.ua)
	req.Header.Set("Accept", "application/json")
	resp, err := m.hc.Do(req)
	if err != nil {
		m.lbPause = time.Now().Add(30 * time.Second)
		log.Println("lb: lookup:", err)
		return Mapping{}, false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		m.lbOff = true
		log.Printf("lb: token rejected (HTTP %d); ListenBrainz lookup is off until restart", resp.StatusCode)
		return Mapping{}, false
	case resp.StatusCode == 429:
		wait := 60 * time.Second
		if s := resp.Header.Get("Retry-After"); s != "" {
			var n int
			if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 && n <= 600 {
				wait = time.Duration(n) * time.Second
			}
		}
		m.lbPause = time.Now().Add(wait)
		log.Printf("lb: rate limited, pausing %v", wait)
		return Mapping{}, false
	case resp.StatusCode >= 500:
		m.lbPause = time.Now().Add(30 * time.Second)
		return Mapping{}, false
	case resp.StatusCode != 200:
		return Mapping{}, false // 204/404: no match
	}
	var r lbResult
	if json.Unmarshal(body, &r) != nil || !UUID.MatchString(r.RecordingMBID) {
		return Mapping{}, false
	}
	// Trust, but check: the matched title must be the one we asked about (modulo decoration).
	if !titleKeys[foldKey(r.RecordingName)] {
		return Mapping{}, false
	}
	mp := Mapping{RecordingMBID: r.RecordingMBID, RecordingName: r.RecordingName, CAAID: r.CAAID}
	if UUID.MatchString(r.ReleaseMBID) {
		mp.ReleaseMBID = r.ReleaseMBID
	}
	if UUID.MatchString(r.ReleaseGroupMBID) {
		mp.ReleaseGroupMBID = r.ReleaseGroupMBID
	}
	if UUID.MatchString(r.CAAReleaseMBID) && r.CAAID != 0 {
		mp.CAAReleaseMBID = r.CAAReleaseMBID
	} else {
		mp.CAAID = 0
	}
	for _, id := range r.ArtistMBIDs {
		if UUID.MatchString(id) {
			mp.ArtistMBIDs = append(mp.ArtistMBIDs, id)
		}
	}
	if len(mp.ArtistMBIDs) == 1 && r.ArtistCreditName != "" { // a lone artist: its credited name is unambiguous
		mp.Artists = []MapArt{{mp.ArtistMBIDs[0], r.ArtistCreditName, ""}}
	}
	return mp, true
}
