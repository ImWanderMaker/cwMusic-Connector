-- cwMusic Connect 스키마 (명세 8.6) — MariaDB 10.6+ / MySQL 8+
-- SPDX-License-Identifier: AGPL-3.0-only
-- 시각은 전부 Unix epoch 밀리초(BIGINT)로 저장한다.
-- 데이터베이스는 utf8mb4로 만들어 두는 것을 권장한다:
--   CREATE DATABASE connect CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;

-- 인스턴스 (단일 행)
CREATE TABLE IF NOT EXISTS instance (
    id                  VARCHAR(36)  NOT NULL,
    singleton_key       TINYINT      NOT NULL DEFAULT 1,
    public_url          VARCHAR(2048) NOT NULL DEFAULT '',
    music_url           VARCHAR(2048) NOT NULL DEFAULT '',
    music_internal_url  VARCHAR(2048) NOT NULL DEFAULT '',
    schema_version      INT          NOT NULL DEFAULT 1,
    setup_done          BOOLEAN      NOT NULL DEFAULT FALSE,
    settings_json       JSON         NOT NULL DEFAULT ('{}'),
    created_at_ms       BIGINT       NOT NULL,
    updated_at_ms       BIGINT       NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_instance_singleton (singleton_key),
    CONSTRAINT chk_instance_singleton CHECK (singleton_key = 1)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Navidrome 계정 (비밀번호는 저장하지 않는다)
CREATE TABLE IF NOT EXISTS account (
    id              VARCHAR(36)  NOT NULL,
    canonical_name  VARCHAR(255) NOT NULL,
    created_at_ms   BIGINT       NOT NULL,
    updated_at_ms   BIGINT       NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_account_canonical_name (canonical_name)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 계정에 등록된 기기
CREATE TABLE IF NOT EXISTS device (
    account_id      VARCHAR(36)  NOT NULL,
    device_id       VARCHAR(128) NOT NULL,
    name            VARCHAR(255) NOT NULL DEFAULT '',
    model           VARCHAR(255) NOT NULL DEFAULT '',
    platform        VARCHAR(64)  NOT NULL DEFAULT '',
    app_version     VARCHAR(64)  NOT NULL DEFAULT '',
    capabilities    JSON         NULL,
    last_seen_ms    BIGINT       NOT NULL DEFAULT 0,
    created_at_ms   BIGINT       NOT NULL,
    updated_at_ms   BIGINT       NOT NULL,
    PRIMARY KEY (account_id, device_id),
    KEY idx_device_last_seen (last_seen_ms),
    CONSTRAINT fk_device_account FOREIGN KEY (account_id)
        REFERENCES account (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 로그인 세션 (토큰 원본이 아닌 해시만 저장)
CREATE TABLE IF NOT EXISTS session (
    id              VARCHAR(36)  NOT NULL,
    account_id      VARCHAR(36)  NOT NULL,
    device_id       VARCHAR(128) NOT NULL,
    family_id       VARCHAR(36)  NOT NULL,
    access_hash     CHAR(64)     NOT NULL,
    refresh_hash    CHAR(64)     NOT NULL,
    expires_at_ms   BIGINT       NOT NULL,
    active_at_ms    BIGINT       NOT NULL,
    revoked_at_ms   BIGINT       NULL,
    created_at_ms   BIGINT       NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_session_access_hash (access_hash),
    UNIQUE KEY uq_session_refresh_hash (refresh_hash),
    KEY idx_session_account (account_id),
    KEY idx_session_family (family_id),
    KEY idx_session_expires (expires_at_ms),
    CONSTRAINT fk_session_device FOREIGN KEY (account_id, device_id)
        REFERENCES device (account_id, device_id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 계정별 재생 상태 (단일 행)
CREATE TABLE IF NOT EXISTS playback (
    account_id       VARCHAR(36)  NOT NULL,
    output_device_id VARCHAR(128) NULL,
    output_rev       BIGINT       NOT NULL DEFAULT 0,
    queue_rev        BIGINT       NOT NULL DEFAULT 0,
    settings_rev     BIGINT       NOT NULL DEFAULT 0,
    state_json       JSON         NULL,
    saved_at_ms      BIGINT       NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id),
    CONSTRAINT fk_playback_account FOREIGN KEY (account_id)
        REFERENCES account (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 재생 대기열 항목
CREATE TABLE IF NOT EXISTS queue_entry (
    account_id      VARCHAR(36)  NOT NULL,
    entry_id        VARCHAR(128) NOT NULL,
    song_id         VARCHAR(255) NOT NULL,
    source          VARCHAR(255) NOT NULL DEFAULT '',
    original_index  INT          NOT NULL DEFAULT 0,
    position        INT          NOT NULL,
    PRIMARY KEY (account_id, entry_id),
    UNIQUE KEY uq_queue_entry_position (account_id, position),
    CONSTRAINT fk_queue_entry_account FOREIGN KEY (account_id)
        REFERENCES account (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 계정별 환경설정 (키-값, 기기 간 동기화용 카운터 포함)
CREATE TABLE IF NOT EXISTS preference (
    account_id      VARCHAR(36)  NOT NULL,
    pref_key        VARCHAR(255) NOT NULL,
    value_json      JSON         NOT NULL,
    changed_at_ms   BIGINT       NOT NULL,
    device_id       VARCHAR(128) NOT NULL DEFAULT '',
    counter         BIGINT       NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, pref_key),
    CONSTRAINT fk_preference_account FOREIGN KEY (account_id)
        REFERENCES account (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 관리자 (단일 행, 비밀번호/복구코드는 해시만 저장)
CREATE TABLE IF NOT EXISTS admin (
    id              TINYINT      NOT NULL,
    username        VARCHAR(128) NOT NULL,
    password_hash   VARCHAR(512) NOT NULL,
    otp_secret      VARCHAR(255) NULL,
    otp_enabled     BOOLEAN      NOT NULL DEFAULT FALSE,
    recovery_hashes JSON         NULL,
    created_at_ms   BIGINT       NOT NULL,
    updated_at_ms   BIGINT       NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_admin_username (username),
    CONSTRAINT chk_admin_singleton CHECK (id = 1)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 감사 로그
CREATE TABLE IF NOT EXISTS audit (
    id              VARCHAR(36)  NOT NULL,
    actor           VARCHAR(255) NOT NULL,
    action          VARCHAR(128) NOT NULL,
    outcome         VARCHAR(64)  NOT NULL,
    details_json    JSON         NULL,
    at_ms           BIGINT       NOT NULL,
    PRIMARY KEY (id),
    KEY idx_audit_at (at_ms),
    KEY idx_audit_actor_at (actor, at_ms)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 스키마 마이그레이션 이력
CREATE TABLE IF NOT EXISTS schema_history (
    version         INT          NOT NULL,
    name            VARCHAR(255) NOT NULL,
    checksum        VARCHAR(128) NOT NULL DEFAULT '',
    applied_at_ms   BIGINT       NOT NULL,
    PRIMARY KEY (version)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
