-- cwMusic Connect 스키마 (명세 8.6) — SQLite
-- SPDX-License-Identifier: AGPL-3.0-only
-- 시각은 전부 Unix epoch 밀리초(INTEGER), JSON은 TEXT, 불리언은 0/1로 저장한다.
-- 연결마다 PRAGMA foreign_keys = ON; 을 켜고, 운영에서는 WAL 모드를 권장한다.

PRAGMA foreign_keys = ON;

-- 인스턴스 (단일 행)
CREATE TABLE IF NOT EXISTS instance (
    id                  TEXT PRIMARY KEY,
    singleton_key       INTEGER NOT NULL DEFAULT 1 UNIQUE CHECK (singleton_key = 1),
    public_url          TEXT NOT NULL DEFAULT '',
    music_url           TEXT NOT NULL DEFAULT '',
    music_internal_url  TEXT NOT NULL DEFAULT '',
    schema_version      INTEGER NOT NULL DEFAULT 1,
    setup_done          INTEGER NOT NULL DEFAULT 0 CHECK (setup_done IN (0, 1)),
    settings_json       TEXT NOT NULL DEFAULT '{}',
    created_at_ms       INTEGER NOT NULL,
    updated_at_ms       INTEGER NOT NULL
);

-- Navidrome 계정 (비밀번호는 저장하지 않는다)
CREATE TABLE IF NOT EXISTS account (
    id              TEXT PRIMARY KEY,
    canonical_name  TEXT NOT NULL UNIQUE,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL
);

-- 계정에 등록된 기기
CREATE TABLE IF NOT EXISTS device (
    account_id      TEXT NOT NULL REFERENCES account (id) ON DELETE CASCADE,
    device_id       TEXT NOT NULL,
    name            TEXT NOT NULL DEFAULT '',
    model           TEXT NOT NULL DEFAULT '',
    platform        TEXT NOT NULL DEFAULT '',
    app_version     TEXT NOT NULL DEFAULT '',
    capabilities    TEXT,               -- JSON
    last_seen_ms    INTEGER NOT NULL DEFAULT 0,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL,
    PRIMARY KEY (account_id, device_id)
);
CREATE INDEX IF NOT EXISTS idx_device_last_seen ON device (last_seen_ms);

-- 로그인 세션 (토큰 원본이 아닌 해시만 저장)
CREATE TABLE IF NOT EXISTS session (
    id              TEXT PRIMARY KEY,
    account_id      TEXT NOT NULL,
    device_id       TEXT NOT NULL,
    family_id       TEXT NOT NULL,
    access_hash     TEXT NOT NULL UNIQUE,
    refresh_hash    TEXT NOT NULL UNIQUE,
    expires_at_ms   INTEGER NOT NULL,
    active_at_ms    INTEGER NOT NULL,
    revoked_at_ms   INTEGER,
    created_at_ms   INTEGER NOT NULL,
    FOREIGN KEY (account_id, device_id)
        REFERENCES device (account_id, device_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_session_account ON session (account_id);
CREATE INDEX IF NOT EXISTS idx_session_family ON session (family_id);
CREATE INDEX IF NOT EXISTS idx_session_expires ON session (expires_at_ms);

-- 계정별 재생 상태 (단일 행)
CREATE TABLE IF NOT EXISTS playback (
    account_id      TEXT PRIMARY KEY REFERENCES account (id) ON DELETE CASCADE,
    output_device_id TEXT,
    output_rev      INTEGER NOT NULL DEFAULT 0,
    queue_rev       INTEGER NOT NULL DEFAULT 0,
    settings_rev    INTEGER NOT NULL DEFAULT 0,
    state_json      TEXT,               -- JSON
    saved_at_ms     INTEGER NOT NULL DEFAULT 0
);

-- 재생 대기열 항목
CREATE TABLE IF NOT EXISTS queue_entry (
    account_id      TEXT NOT NULL REFERENCES account (id) ON DELETE CASCADE,
    entry_id        TEXT NOT NULL,
    song_id         TEXT NOT NULL,
    source          TEXT NOT NULL DEFAULT '',
    original_index  INTEGER NOT NULL DEFAULT 0,
    position        INTEGER NOT NULL,
    PRIMARY KEY (account_id, entry_id),
    UNIQUE (account_id, position)
);

-- 계정별 환경설정 (키-값, 기기 간 동기화용 카운터 포함)
CREATE TABLE IF NOT EXISTS preference (
    account_id      TEXT NOT NULL REFERENCES account (id) ON DELETE CASCADE,
    pref_key        TEXT NOT NULL,
    value_json      TEXT NOT NULL,      -- JSON
    changed_at_ms   INTEGER NOT NULL,
    device_id       TEXT NOT NULL DEFAULT '',
    counter         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, pref_key)
);

-- 관리자 (단일 행, 비밀번호/복구코드는 해시만 저장)
CREATE TABLE IF NOT EXISTS admin (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    username        TEXT NOT NULL UNIQUE,
    password_hash   TEXT NOT NULL,
    otp_secret      TEXT,
    otp_enabled     INTEGER NOT NULL DEFAULT 0 CHECK (otp_enabled IN (0, 1)),
    recovery_hashes TEXT,               -- JSON 배열
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL
);

-- 감사 로그
CREATE TABLE IF NOT EXISTS audit (
    id              TEXT PRIMARY KEY,
    actor           TEXT NOT NULL,
    action          TEXT NOT NULL,
    outcome         TEXT NOT NULL,
    details_json    TEXT,               -- JSON
    at_ms           INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_at ON audit (at_ms);
CREATE INDEX IF NOT EXISTS idx_audit_actor_at ON audit (actor, at_ms);

-- 스키마 마이그레이션 이력
CREATE TABLE IF NOT EXISTS schema_history (
    version         INTEGER PRIMARY KEY,
    name            TEXT NOT NULL,
    checksum        TEXT NOT NULL DEFAULT '',
    applied_at_ms   INTEGER NOT NULL
);
