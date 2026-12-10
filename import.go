package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	importBatch       = 1000
	importMaxListens  = 1_000_000 // per upload
	importMaxUnzipped = 2 << 30   // decompressed bytes read from one archive
)

// importState holds one import job per user; only one runs at a time server-wide.
type importState struct {
	mu      sync.Mutex
	jobs    map[int64]*importJob
	running bool
}

type importJob struct {
	State   string `json:"state"` // running | done | error
	Read    int64  `json:"read"`
	Added   int64  `json:"added"`
	Skipped int64  `json:"skipped"` // duplicates and invalid lines
	Error   string `json:"error,omitempty"`
}

func (a *API) mountImport(mux *http.ServeMux) {
	if a.login == nil {
		return
	}
	mux.HandleFunc("POST /api/import", a.importUpload)
	mux.HandleFunc("GET /api/import", a.importStatus)
}

func (a *API) importStatus(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	u := a.login.sessionUser(r)
	if u == nil {
		apiErr(w, 401, "Not signed in.")
		return
	}
	a.imp.mu.Lock()
	j := a.imp.jobs[u.ID]
	var snap importJob
	if j != nil {
		snap = *j
	}
	a.imp.mu.Unlock()
	if j == nil {
		snap.State = "idle"
	}
	writeJSON(w, 200, snap)
}

func (a *API) importUpload(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !a.login.sameOrigin(r) {
		apiErr(w, 403, "Bad origin.")
		return
	}
	u := a.login.sessionUser(r)
	if u == nil {
		apiErr(w, 401, "Not signed in.")
		return
	}
	a.imp.mu.Lock()
	if a.imp.running {
		a.imp.mu.Unlock()
		apiErr(w, 429, "Another import is running. Try again in a few minutes.")
		return
	}
	a.imp.running = true
	a.imp.mu.Unlock()
	release := func() { a.imp.mu.Lock(); a.imp.running = false; a.imp.mu.Unlock() }

	// A big upload takes longer than the server-wide read timeout.
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(15 * time.Minute))

	tmp, err := os.CreateTemp(a.dataDir, "import-*.part")
	if err != nil {
		release()
		apiErr(w, 500, "Cannot store the upload.")
		return
	}
	_, err = io.Copy(tmp, http.MaxBytesReader(w, r.Body, a.maxImportBytes))
	tmp.Close()
	if err != nil {
		os.Remove(tmp.Name())
		release()
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			apiErr(w, 413, fmt.Sprintf("File too large (max %d MB).", a.maxImportBytes>>20))
		} else {
			apiErr(w, 400, "Upload failed.")
		}
		return
	}

	job := &importJob{State: "running"}
	a.imp.mu.Lock()
	if a.imp.jobs == nil {
		a.imp.jobs = map[int64]*importJob{}
	}
	a.imp.jobs[u.ID] = job
	a.imp.mu.Unlock()

	go func() {
		defer release()
		defer os.Remove(tmp.Name())
		err := a.runImport(job, u.ID, tmp.Name())
		a.imp.mu.Lock()
		if err != nil {
			job.State, job.Error = "error", err.Error()
		} else {
			job.State = "done"
		}
		a.imp.mu.Unlock()
		a.mb.Kick()
	}()
	writeJSON(w, 202, job)
}

// runImport reads a ListenBrainz export: a ZIP holding listens/<year>/<month>.jsonl,
// or a single .jsonl file (one listen per line).
func (a *API) runImport(job *importJob, uid int64, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return errors.New("cannot read the upload")
	}
	defer f.Close()

	var magic [4]byte
	io.ReadFull(f, magic[:])
	f.Seek(0, io.SeekStart)

	now := time.Now()
	batch := make([]Listen, 0, importBatch)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		n, err := a.store.InsertListens(uid, batch, now.Unix(), a.lim.MBQueuePerUser)
		if err != nil {
			return errors.New("failed to save listens")
		}
		a.imp.mu.Lock()
		job.Added += int64(n)
		job.Skipped += int64(len(batch) - n)
		a.imp.mu.Unlock()
		batch = batch[:0]
		return nil
	}
	feed := func(r io.Reader) error {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			a.imp.mu.Lock()
			job.Read++
			over := job.Read > importMaxListens
			a.imp.mu.Unlock()
			if over {
				return fmt.Errorf("too many listens in one import (max %d)", importMaxListens)
			}
			l, ok := parseExportLine(line, now)
			if !ok {
				a.imp.mu.Lock()
				job.Skipped++
				a.imp.mu.Unlock()
				continue
			}
			batch = append(batch, l)
			if len(batch) >= importBatch {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return sc.Err()
	}

	if bytes.Equal(magic[:], []byte("PK\x03\x04")) {
		st, _ := f.Stat()
		zr, err := zip.NewReader(f, st.Size())
		if err != nil {
			return errors.New("not a valid ZIP file")
		}
		found := false
		var budget int64 = importMaxUnzipped
		for _, zf := range zr.File {
			name := strings.ToLower(zf.Name)
			if zf.FileInfo().IsDir() || !strings.HasSuffix(name, ".jsonl") || !strings.HasPrefix(path.Clean(name), "listens/") {
				continue // user.json, feedback and pinned recordings are not imported
			}
			found = true
			rc, err := zf.Open()
			if err != nil {
				return errors.New("cannot read " + zf.Name)
			}
			err = feed(io.LimitReader(rc, budget))
			rc.Close()
			if err != nil {
				return err
			}
			budget -= int64(zf.UncompressedSize64)
			if budget <= 0 {
				return errors.New("archive is too large when decompressed")
			}
		}
		if !found {
			return errors.New("no listens/*.jsonl found in the ZIP (is this a ListenBrainz export?)")
		}
	} else if err := feed(f); err != nil {
		return err
	}
	return flush()
}

// parseExportLine converts one listen of the ListenBrainz export format.
func parseExportLine(line []byte, now time.Time) (Listen, bool) {
	var rl struct {
		ListenedAt json.Number     `json:"listened_at"` // the export writes it as a float, e.g. 1787877426.0
		TM         json.RawMessage `json:"track_metadata"`
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&rl) != nil || rl.ListenedAt == "" || len(rl.TM) == 0 {
		return Listen{}, false
	}
	ts, ok := numToInt64(rl.ListenedAt)
	if !ok {
		return Listen{}, false
	}
	if ts < listenMinimumTS || ts > now.Add(24*time.Hour).Unix() || len(rl.TM) > maxListenSize {
		return Listen{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(rl.TM))
	dec.UseNumber()
	var tm map[string]any
	if dec.Decode(&tm) != nil {
		return Listen{}, false
	}
	artist, _ := tm["artist_name"].(string)
	track, _ := tm["track_name"].(string)
	artist, track = strings.TrimSpace(artist), strings.TrimSpace(track)
	if artist == "" || track == "" {
		return Listen{}, false
	}
	l := Listen{ListenedAt: ts, ArtistName: artist, TrackName: track}
	if rel, ok := tm["release_name"].(string); ok {
		l.Release = rel
	}
	info, _ := tm["additional_info"].(map[string]any)
	if v, ok := info["duration_ms"].(json.Number); ok {
		l.DurationMS, _ = numToInt64(v)
	} else if v, ok := info["duration"].(json.Number); ok {
		sec, _ := numToInt64(v)
		l.DurationMS = sec * 1000
	}
	if l.DurationMS < 0 || l.DurationMS > maxDurationMS {
		l.DurationMS = 0
	}

	// Reuse MBIDs we are given instead of asking MusicBrainz again.
	if mp, ok := tm["mbid_mapping"].(map[string]any); ok && len(mp) > 0 {
		if b, err := json.Marshal(mp); err == nil {
			l.Mapping = string(b)
		}
	} else if rec, _ := info["recording_mbid"].(string); rec != "" {
		mp := map[string]any{"recording_mbid": rec}
		if v, _ := info["release_mbid"].(string); v != "" {
			mp["release_mbid"] = v
		}
		if v, ok := info["artist_mbids"]; ok {
			mp["artist_mbids"] = v
		}
		if b, err := json.Marshal(mp); err == nil {
			l.Mapping = string(b)
		}
	}
	delete(tm, "mbid_mapping") // stored separately; re-attached when listens are read
	meta, err := json.Marshal(tm)
	if err != nil {
		return Listen{}, false
	}
	l.Meta = meta
	return l, true
}

// numToInt64 accepts integers and whole-or-fractional floats ("1787877426.0").
func numToInt64(n json.Number) (int64, bool) {
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	f, err := n.Float64()
	if err != nil || f != f || f > 1e15 || f < -1e15 {
		return 0, false
	}
	return int64(f), true
}
