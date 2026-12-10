package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
)

// migrate upgrades databases created by earlier versions.
func (s *Store) migrate() error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='mb_id'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN mb_id TEXT`); err != nil {
			return err
		}
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('listens') WHERE name='mapped_at'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(`ALTER TABLE listens ADD COLUMN mapped_at INTEGER`); err != nil {
			return err
		}
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('listens') WHERE name='artwork'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(`ALTER TABLE listens ADD COLUMN artwork TEXT`); err != nil { // NULL = not tried, '' = none found
			return err
		}
	}
	for _, q := range []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS users_mb ON users(mb_id) WHERE mb_id IS NOT NULL`,
		`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// SessionKey returns the HMAC key for session cookies, creating it on first use.
func (s *Store) SessionKey() ([]byte, error) {
	get := func() (string, error) {
		var v string
		err := s.db.QueryRow(`SELECT v FROM meta WHERE k='session_key'`).Scan(&v)
		return v, err
	}
	v, err := get()
	if errors.Is(err, sql.ErrNoRows) {
		b := make([]byte, 32)
		rand.Read(b)
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO meta(k,v) VALUES('session_key',?)`, hex.EncodeToString(b)); err != nil {
			return nil, err
		}
		v, err = get()
	}
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(v)
}

func (s *Store) UserByID(id int64) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(`SELECT id,name,token FROM users WHERE id=?`, id).Scan(&u.ID, &u.Name, &u.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Store) UserByMBID(mbid string) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(`SELECT id,name,token FROM users WHERE mb_id=?`, mbid).Scan(&u.ID, &u.Name, &u.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// ClaimByName links an existing, not yet linked user (e.g. one made with the
// adduser command) to a MusicBrainz account. Reports whether a user was claimed.
func (s *Store) ClaimByName(name, mbid string) (*User, error) {
	res, err := s.db.Exec(`UPDATE users SET mb_id=? WHERE name=? AND mb_id IS NULL`, mbid, name)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil
	}
	return s.UserByMBID(mbid)
}

func (s *Store) CreateLinkedUser(name, token, mbid string, now int64) (*User, error) {
	if _, err := s.db.Exec(`INSERT INTO users(name,token,created,mb_id) VALUES(?,?,?,?)`, name, token, now, mbid); err != nil {
		return nil, err
	}
	return s.UserByMBID(mbid)
}

func (s *Store) SetToken(uid int64, token string) error {
	_, err := s.db.Exec(`UPDATE users SET token=? WHERE id=?`, token, uid)
	return err
}

func (s *Store) RenameUser(old, new string) error {
	res, err := s.db.Exec(`UPDATE users SET name=? WHERE name=?`, new, old)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such user: " + old)
	}
	return nil
}

// ResolverUpgrade re-opens earlier misses once, when the matching logic improves.
func (s *Store) ResolverUpgrade(version int) error {
	var have int
	var v string
	if err := s.db.QueryRow(`SELECT v FROM meta WHERE k='resolver_version'`).Scan(&v); err == nil {
		fmt.Sscanf(v, "%d", &have)
	}
	if have >= version {
		return nil
	}
	if _, err := s.db.Exec(`UPDATE listens SET mapping=NULL, mapped_at=NULL WHERE mapping='{}'`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM mb_cache WHERE result='{}'`); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES('resolver_version',?)`, fmt.Sprint(version))
	return err
}

// RequeueOldMisses makes up to limit listens that missed before ts resolvable again.
func (s *Store) RequeueOldMisses(before int64, limit int) (int64, error) {
	res, err := s.db.Exec(`UPDATE listens SET mapping=NULL WHERE id IN
		(SELECT id FROM listens WHERE mapping='{}' AND (mapped_at IS NULL OR mapped_at<?) LIMIT ?)`, before, limit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
