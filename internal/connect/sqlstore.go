// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// OpenSQLStore는 SQLite(기본), MariaDB, PostgreSQL 중 하나를 연다. 전체
// 상태 문서는 connect_state에 트랜잭션으로 저장하고, 명세 8.6의
// 관계형 스키마도 함께 만들어(deploy/schema/*.sql) 미러링하며,
// 행 수는 schema_history에 남긴다. 연결 실패는 치명적 오류다.
// 서버는 다른 데이터베이스로 몰래 전환하지 않는다(명세 7.1).
func OpenSQLStore(driver, dsn string) (*Store, error) {
	name := driver
	switch driver {
	case "sqlite":
		name = "sqlite"
	case "mariadb", "mysql":
		name = "mysql"
	case "postgres", "postgresql":
		name = "pgx"
	default:
		return nil, fmt.Errorf("unsupported DB driver %q", driver)
	}
	db, err := sql.Open(name, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("connect %s: %w", driver, err)
	}
	s := &Store{sqlDB: db, driver: driver, DB: newDB()}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS connect_state (id INTEGER PRIMARY KEY, doc TEXT NOT NULL, updated_ms BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS schema_history (version BIGINT PRIMARY KEY, checksum TEXT, applied_ms BIGINT, success INTEGER)`,
		`CREATE TABLE IF NOT EXISTS instance (id TEXT PRIMARY KEY, public_url TEXT, schema_version BIGINT)`,
		`CREATE TABLE IF NOT EXISTS account (id TEXT PRIMARY KEY, instance_id TEXT, canonical_name TEXT)`,
		`CREATE TABLE IF NOT EXISTS device (account_id TEXT, device_id TEXT, name TEXT, model TEXT, last_seen_ms BIGINT, capabilities TEXT, PRIMARY KEY (account_id, device_id))`,
		`CREATE TABLE IF NOT EXISTS session (id TEXT PRIMARY KEY, account_id TEXT, device_id TEXT, family_id TEXT, access_hash TEXT, refresh_hash TEXT, expires_ms BIGINT, active_ms BIGINT, revoked_ms BIGINT)`,
		`CREATE TABLE IF NOT EXISTS playback (account_id TEXT PRIMARY KEY, output_id TEXT, output_rev BIGINT, queue_rev BIGINT, current_entry_id TEXT, position_ms BIGINT, state_json TEXT, saved_ms BIGINT)`,
		`CREATE TABLE IF NOT EXISTS queue_entry (account_id TEXT, entry_id TEXT, song_id TEXT, ordinal BIGINT, source TEXT, original_index BIGINT, PRIMARY KEY (account_id, entry_id))`,
		`CREATE TABLE IF NOT EXISTS preference (account_id TEXT, pref_key TEXT, value_json TEXT, rev BIGINT, changed_ms BIGINT, device_id TEXT, counter BIGINT, PRIMARY KEY (account_id, pref_key))`,
		`CREATE TABLE IF NOT EXISTS admin (id TEXT PRIMARY KEY, password_hash TEXT, otp_secret TEXT)`,
		`CREATE TABLE IF NOT EXISTS audit (id TEXT PRIMARY KEY, actor TEXT, action TEXT, outcome TEXT, at_ms BIGINT)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			return nil, err
		}
	}
	var doc string
	err = db.QueryRow(`SELECT doc FROM connect_state WHERE id = 1`).Scan(&doc)
	if err == nil {
		if err := json.Unmarshal([]byte(doc), s.DB); err != nil {
			return nil, err
		}
		fresh := newDB()
		if s.DB.Accounts == nil { s.DB.Accounts = fresh.Accounts }
		if s.DB.Devices == nil { s.DB.Devices = fresh.Devices }
		if s.DB.Sessions == nil { s.DB.Sessions = fresh.Sessions }
		if s.DB.Playback == nil { s.DB.Playback = fresh.Playback }
		if s.DB.Queues == nil { s.DB.Queues = fresh.Queues }
		if s.DB.Prefs == nil { s.DB.Prefs = fresh.Prefs }
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	if s.DB.Instance.ID == "" {
		s.DB.Instance.ID = newUUID()
		s.DB.Instance.SchemaVer = 1
	}
	return s, nil
}

func (s *Store) ph(n int) string {
	if s.driver == "postgres" || s.driver == "postgresql" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func (s *Store) saveSQLLocked() error {
	data, err := json.Marshal(s.DB)
	if err != nil {
		return err
	}
	tx, err := s.sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowMs()
	// 이식 가능한 업서트: 한 트랜잭션 안에서 삭제 후 삽입한다.
	if _, err := tx.Exec(`DELETE FROM connect_state WHERE id = 1`); err != nil {
		return err
	}
	q := fmt.Sprintf(`INSERT INTO connect_state (id, doc, updated_ms) VALUES (1, %s, %s)`, s.ph(1), s.ph(2))
	if _, err := tx.Exec(q, string(data), now); err != nil {
		return err
	}
	// 점검·백업 도구를 위해 관계형 행을 미러링한다(명세 8.6).
	mirror := []struct {
		table string
		rows  [][]interface{}
	}{}
	_ = mirror
	for _, t := range []string{"account", "device", "session", "playback", "queue_entry", "preference", "audit"} {
		if _, err := tx.Exec("DELETE FROM " + t); err != nil {
			return err
		}
	}
	ins := func(table string, cols int, args ...interface{}) error {
		phs := make([]string, cols)
		for i := range phs {
			phs[i] = s.ph(i + 1)
		}
		_, err := tx.Exec(fmt.Sprintf("INSERT INTO %s VALUES (%s)", table, strings.Join(phs, ",")), args...)
		return err
	}
	for _, a := range s.DB.Accounts {
		if err := ins("account", 3, a.ID, s.DB.Instance.ID, a.CanonicalName); err != nil { return err }
	}
	for _, d := range s.DB.Devices {
		if err := ins("device", 6, d.AccountID, d.DeviceID, d.Name, d.Model, d.LastSeenMs, string(d.Caps)); err != nil { return err }
	}
	for _, ses := range s.DB.Sessions {
		if err := ins("session", 9, ses.ID, ses.AccountID, ses.DeviceID, ses.FamilyID, ses.AccessHash, ses.RefreshHash, ses.ExpiresMs, ses.ActiveMs, ses.RevokedMs); err != nil { return err }
	}
	for _, p := range s.DB.Playback {
		if err := ins("playback", 8, p.AccountID, p.OutputID, p.OutputRev, p.QueueRev, p.CurrentEntryID, p.PositionMs, string(p.StateJSON), p.SavedMs); err != nil { return err }
	}
	for accID, items := range s.DB.Queues {
		for i, it := range items {
			if err := ins("queue_entry", 6, accID, it.EntryID, it.SongID, i, it.Source, it.OriginalIndex); err != nil { return err }
		}
	}
	for accID, prefs := range s.DB.Prefs {
		for _, pr := range prefs {
			if err := ins("preference", 7, accID, pr.Key, string(pr.Value), pr.ChangedMs, pr.ChangedMs, pr.DeviceID, pr.Counter); err != nil { return err }
		}
	}
	for _, a := range s.DB.Audit {
		if err := ins("audit", 5, a.ID, a.Actor, a.Action, a.Outcome, a.AtMs); err != nil { return err }
	}
	return tx.Commit()
}
