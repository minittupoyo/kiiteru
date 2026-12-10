package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  token TEXT NOT NULL UNIQUE,
  created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS listens (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL,
  listened_at INTEGER NOT NULL,
  inserted_at INTEGER NOT NULL,
  track_name TEXT NOT NULL,
  artist_name TEXT NOT NULL,
  release_name TEXT,
  duration_ms INTEGER,
  meta TEXT NOT NULL,          -- track_metadata JSON as submitted
  mapping TEXT,                -- mbid_mapping JSON (NULL = not resolved yet)
  UNIQUE (user_id, listened_at, track_name)
);
CREATE INDEX IF NOT EXISTS listens_user_ts ON listens (user_id, listened_at DESC);
CREATE INDEX IF NOT EXISTS listens_unmapped ON listens (id) WHERE mapping IS NULL;
CREATE TABLE IF NOT EXISTS mb_cache (
  key TEXT PRIMARY KEY,        -- lower(artist)\x00lower(track)
  result TEXT NOT NULL,        -- mbid_mapping JSON, or '{}' for a confirmed miss
  fetched INTEGER NOT NULL
);
`

type Store struct{ db *sql.DB }

func OpenStore(path string) (*Store, error) {
	// WAL + relaxed fsync: fast writes, still crash-safe against app crashes.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	s := &Store{db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

type User struct {
	ID    int64
	Name  string
	Token string
}

func (s *Store) UserByToken(token string) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(`SELECT id,name,token FROM users WHERE token=?`, token).Scan(&u.ID, &u.Name, &u.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Store) UserByName(name string) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(`SELECT id,name,token FROM users WHERE name=?`, name).Scan(&u.ID, &u.Name, &u.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Store) CreateUser(name, token string, now int64) error {
	_, err := s.db.Exec(`INSERT INTO users(name,token,created) VALUES(?,?,?)`, name, token, now)
	return err
}

type Listen struct {
	ListenedAt int64
	TrackName  string
	ArtistName string
	Release    string
	DurationMS int64
	Meta       json.RawMessage
	Mapping    string // mbid_mapping JSON when already known (e.g. from a ListenBrainz export)
}

// InsertListens inserts in one transaction; duplicates are silently ignored (as ListenBrainz does).
func (s *Store) InsertListens(uid int64, ls []Listen, now int64, queueCap int) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	st, err := tx.Prepare(`INSERT OR IGNORE INTO listens
	  (user_id,listened_at,inserted_at,track_name,artist_name,release_name,duration_ms,meta,mapping,mapped_at)
	  VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer st.Close()
	// A user with a long unresolved backlog gets further listens stored without
	// MusicBrainz matching ('{}' = treated as resolved), so one user cannot
	// monopolise the 1 req/s MusicBrainz budget.
	inserted, unmapped := 0, 0
	if queueCap > 0 {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM listens WHERE user_id=? AND mapping IS NULL`, uid).Scan(&unmapped); err != nil {
			return 0, err
		}
	}
	for _, l := range ls {
		var mapping any
		switch {
		case l.Mapping != "":
			mapping = l.Mapping
		case queueCap > 0 && unmapped >= queueCap:
			mapping = "{}"
		default:
			unmapped++
		}
		var mappedAt any
		if mapping != nil {
			mappedAt = now
		}
		res, err := st.Exec(uid, l.ListenedAt, now, l.TrackName, l.ArtistName, nullStr(l.Release), nullInt(l.DurationMS), string(l.Meta), mapping, mappedAt)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			inserted++
		}
	}
	return inserted, tx.Commit()
}

func (s *Store) DeleteListen(uid, ts int64, msid string) (bool, error) {
	// msid is derived from the row id (see api.go); we match on timestamp + msid.
	rows, err := s.db.Query(`SELECT id FROM listens WHERE user_id=? AND listened_at=?`, uid, ts)
	if err != nil {
		return false, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if msidFor(id) == msid {
			_, err := s.db.Exec(`DELETE FROM listens WHERE id=?`, id)
			return err == nil, err
		}
	}
	return false, nil
}

type ListenRow struct {
	ID         int64
	ListenedAt int64
	InsertedAt int64
	Meta       string
	Mapping    sql.NullString
	Artwork    sql.NullString
}

// ListListens returns listens in descending listened_at order. Exactly one of
// maxTS/minTS may be >0 (0 = unset). With minTS, ListenBrainz still returns
// descending order, but the window starts just after minTS (oldest first selection).
func (s *Store) ListListens(uid int64, maxTS, minTS int64, count int) ([]ListenRow, error) {
	var q string
	var args []any
	switch {
	case minTS > 0:
		q = `SELECT * FROM (SELECT id,listened_at,inserted_at,meta,mapping,artwork FROM listens
		     WHERE user_id=? AND listened_at>? ORDER BY listened_at ASC LIMIT ?) ORDER BY listened_at DESC`
		args = []any{uid, minTS, count}
	case maxTS > 0:
		q = `SELECT id,listened_at,inserted_at,meta,mapping,artwork FROM listens
		     WHERE user_id=? AND listened_at<? ORDER BY listened_at DESC LIMIT ?`
		args = []any{uid, maxTS, count}
	default:
		q = `SELECT id,listened_at,inserted_at,meta,mapping,artwork FROM listens
		     WHERE user_id=? ORDER BY listened_at DESC LIMIT ?`
		args = []any{uid, count}
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ListenRow
	for rows.Next() {
		var r ListenRow
		if err := rows.Scan(&r.ID, &r.ListenedAt, &r.InsertedAt, &r.Meta, &r.Mapping, &r.Artwork); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CountListens(uid int64) (n int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE user_id=?`, uid).Scan(&n)
	return
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func nullInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

// CountSince counts listens a user added (by insertion time) since ts.
func (s *Store) CountSince(uid, ts int64) (n int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM listens WHERE user_id=? AND inserted_at>=?`, uid, ts).Scan(&n)
	return
}

func (s *Store) CountUsers() (n int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return
}
