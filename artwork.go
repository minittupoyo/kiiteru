package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Cover art for tracks MusicBrainz does not have (doujin, Vocaloid, ...) is looked
// up in the iTunes Search API. This only adds a picture; no MBIDs come from it.

type itunesSearch struct {
	Results []struct {
		TrackName      string `json:"trackName"`
		ArtistName     string `json:"artistName"`
		CollectionName string `json:"collectionName"`
		ArtworkURL100  string `json:"artworkUrl100"`
	} `json:"results"`
}

type artworkFinder struct {
	enabled bool
	base    string
	country string
	gap     time.Duration // conservative: the API is rate limited per IP
	next    time.Time
	hc      *http.Client
}

func newArtworkFinder(enabled bool, country string) *artworkFinder {
	return &artworkFinder{enabled: enabled, base: "https://itunes.apple.com", country: country,
		gap: 4 * time.Second, hc: &http.Client{Timeout: 15 * time.Second}}
}

// RunArtwork periodically fills in covers for confirmed MusicBrainz misses.
func (m *MBResolver) RunArtwork(ctx context.Context) {
	if m.art == nil || !m.art.enabled {
		return
	}
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		if wait := m.artworkPass(ctx); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// artworkPass handles a few tracks; it returns how long to back off, if at all.
func (m *MBResolver) artworkPass(ctx context.Context) time.Duration {
	rows, err := m.store.db.Query(`SELECT artist_name,track_name FROM listens
		WHERE mapping='{}' AND artwork IS NULL GROUP BY lower(artist_name),lower(track_name) ORDER BY MAX(id) DESC LIMIT 15`)
	if err != nil {
		log.Println("art: query:", err)
		return time.Minute
	}
	type tk struct{ artist, track string }
	var todo []tk
	for rows.Next() {
		var t tk
		rows.Scan(&t.artist, &t.track)
		todo = append(todo, t)
	}
	rows.Close()
	for _, t := range todo {
		if ctx.Err() != nil {
			return 0
		}
		u, err := m.art.find(ctx, t.artist, t.track)
		if err != nil {
			log.Println("art:", err)
			return 5 * time.Minute
		}
		m.store.db.Exec(`UPDATE listens SET artwork=? WHERE mapping='{}' AND artwork IS NULL
			AND lower(artist_name)=lower(?) AND lower(track_name)=lower(?)`, u, t.artist, t.track) // '' = looked, none
	}
	return 0
}

// find returns a 250px cover URL for the track, or "" when there is no confident match.
func (a *artworkFinder) find(ctx context.Context, artist, track string) (string, error) {
	titles := titleVariants(track)
	pieces := artistPieces(artist)
	if len(titles) == 0 || len(pieces) == 0 {
		return "", nil
	}
	if d := time.Until(a.next); d > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(d):
		}
	}
	a.next = time.Now().Add(a.gap)

	term := pieces[0] + " " + titles[min(1, len(titles)-1)]
	q := url.Values{"term": {term}, "country": {a.country}, "media": {"music"}, "entity": {"song"}, "limit": {"8"}}
	req, _ := http.NewRequestWithContext(ctx, "GET", a.base+"/search?"+q.Encode(), nil)
	req.Header.Set("Accept", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", &httpErr{resp.StatusCode}
	}
	var r itunesSearch
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r); err != nil {
		return "", err
	}

	tkeys := map[string]bool{foldKey(track): true}
	for _, t := range titles {
		tkeys[foldKey(t)] = true
	}
	ak := foldKey(pieces[0])
	for _, it := range r.Results {
		an := foldKey(it.ArtistName)
		if !tkeys[foldKey(it.TrackName)] || ak == "" || an == "" || !(strings.Contains(an, ak) || strings.Contains(ak, an)) {
			continue
		}
		if !strings.HasPrefix(it.ArtworkURL100, "https://") {
			continue
		}
		return strings.Replace(it.ArtworkURL100, "100x100bb", "250x250bb", 1), nil
	}
	return "", nil
}

type httpErr struct{ code int }

func (e *httpErr) Error() string { return "itunes: HTTP " + http.StatusText(e.code) }
