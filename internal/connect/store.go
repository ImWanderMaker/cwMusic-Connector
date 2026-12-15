// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// 영속 모델. 기본 백엔드는 원자적 JSON 문서 저장소다
// (외부 의존성 없음). deploy/schema/*.sql에 동등한
// 명세 8.6의 SQLite/MariaDB/PostgreSQL 스키마가 외부 DB 빌드용으로 들어 있다.
type Instance struct {
	ID           string `json:"id"`
	PublicURL    string `json:"publicUrl"`
	MusicURL     string `json:"musicUrl"`     // 클라이언트에 보여줄 공개 Navidrome 주소
	MusicInternal string `json:"musicInternal"` // Connect가 계정 확인에 쓰는 주소
	SchemaVer    int    `json:"schemaVersion"`
	SetupDone    bool   `json:"setupDone"`
}

type Admin struct {
	Username     string   `json:"username"`
	PasswordHash string   `json:"passwordHash"`
	OTPSecret    string   `json:"otpSecret,omitempty"`
	OTPEnabled   bool     `json:"otpEnabled"`
	RecoveryHash []string `json:"recoveryHash,omitempty"`
}

type Settings struct {
	DeviceLimit     int      `json:"deviceLimit"`     // 0이면 무제한
	InactiveDays    int      `json:"inactiveDays"`    // 기본값 180
	AdminAllowIPs   []string `json:"adminAllowIps"`
	TVPairing       bool     `json:"tvPairing"`
	BackupEnabled   bool     `json:"backupEnabled"`
	BackupHour      int      `json:"backupHour"`
	BackupKeepDays  int      `json:"backupKeepDays"`
	WebhookURL      string   `json:"webhookUrl,omitempty"`
	SourceURL       string   `json:"sourceUrl"`
}

type Account struct {
	ID            string `json:"id"`
	CanonicalName string `json:"canonicalName"`
}

type Device struct {
	AccountID string          `json:"accountId"`
	DeviceID  string          `json:"deviceId"`
	Name      string          `json:"name"`
	Model     string          `json:"model"`
	Platform  string          `json:"platform"`
	AppVer    string          `json:"appVersion"`
	Caps      json.RawMessage `json:"capabilities,omitempty"`
	LastSeenMs int64          `json:"lastSeenMs"`
}

type Session struct {
	ID          string `json:"id"`
	AccountID   string `json:"accountId"`
	DeviceID    string `json:"deviceId"`
	FamilyID    string `json:"familyId"`
	AccessHash  string `json:"accessHash"`
	RefreshHash string `json:"refreshHash"`
	ExpiresMs   int64  `json:"expiresMs"`
	ActiveMs    int64  `json:"activeMs"`
	RevokedMs   int64  `json:"revokedMs,omitempty"`
	PrevRefresh []string `json:"prevRefresh,omitempty"`
}

type QueueItem struct {
	EntryID       string `json:"entryId"`
	SongID        string `json:"songId"`
	Source        string `json:"source"`
	OriginalIndex int    `json:"originalIndex"`
}

type Playback struct {
	AccountID   string          `json:"accountId"`
	OutputID    string          `json:"outputId,omitempty"`
	OutputRev   int64           `json:"outputRev"`
	QueueRev    int64           `json:"queueRev"`
	SettingsRev int64           `json:"settingsRev"`
	StateJSON   json.RawMessage `json:"stateJson,omitempty"`
	Epoch       int64           `json:"epoch"`
	Seq         int64           `json:"seq"`
	CurrentEntryID string       `json:"currentEntryId,omitempty"`
	PositionMs  int64           `json:"positionMs"`
	SavedMs     int64           `json:"savedMs"`
}

type Pref struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	ChangedMs int64           `json:"changedAtMs"`
	DeviceID  string          `json:"deviceId"`
	Counter   int64           `json:"counter"`
}

type Audit struct {
	ID      string `json:"id"`
	Actor   string `json:"actor"`
	Action  string `json:"action"`
	Outcome string `json:"outcome"`
	AtMs    int64  `json:"atMs"`
}

type DB struct {
	Instance Instance              `json:"instance"`
	Admin    *Admin                `json:"admin,omitempty"`
	Settings Settings              `json:"settings"`
	Accounts map[string]*Account   `json:"accounts"` // 정규 이름 기준
	Devices  map[string]*Device    `json:"devices"`  // 계정ID|기기ID
	Sessions map[string]*Session   `json:"sessions"` // 세션 ID 기준
	Playback map[string]*Playback  `json:"playback"` // 계정ID 기준
	Queues   map[string][]QueueItem `json:"queues"`  // 계정ID 기준
	Prefs    map[string]map[string]*Pref `json:"prefs"` // 계정ID -> 키
	Audit    []Audit               `json:"audit"`
}

func newDB() *DB {
	return &DB{
		Settings: Settings{InactiveDays: 180, BackupEnabled: true, BackupHour: 3, BackupKeepDays: 7,
			SourceURL: "https://github.com/ImWanderMaker/cwMusic-Connect"},
		Accounts: map[string]*Account{}, Devices: map[string]*Device{},
		Sessions: map[string]*Session{}, Playback: map[string]*Playback{},
		Queues: map[string][]QueueItem{}, Prefs: map[string]map[string]*Pref{},
	}
}

type Store struct {
	mu     sync.Mutex
	path   string
	sqlDB  *sql.DB
	driver string
	DB     *DB
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, DB: newDB()}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, s.DB); err != nil {
			return nil, err
		}
		// 옛 파일이나 일부만 있는 파일의 nil 맵을 다시 초기화한다.
		fresh := newDB()
		if s.DB.Accounts == nil { s.DB.Accounts = fresh.Accounts }
		if s.DB.Devices == nil { s.DB.Devices = fresh.Devices }
		if s.DB.Sessions == nil { s.DB.Sessions = fresh.Sessions }
		if s.DB.Playback == nil { s.DB.Playback = fresh.Playback }
		if s.DB.Queues == nil { s.DB.Queues = fresh.Queues }
		if s.DB.Prefs == nil { s.DB.Prefs = fresh.Prefs }
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if s.DB.Instance.ID == "" {
		s.DB.Instance.ID = newUUID()
		s.DB.Instance.SchemaVer = 1
	}
	return s, nil
}

// SaveLocked는 s.mu를 잡은 상태에서 호출해야 한다. 원자적으로 교체한다.
func (s *Store) SaveLocked() error {
	if s.sqlDB != nil {
		return s.saveSQLLocked()
	}
	data, err := json.Marshal(s.DB)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) auditLocked(actor, action, outcome string) {
	s.DB.Audit = append(s.DB.Audit, Audit{ID: newUUID(), Actor: actor, Action: action, Outcome: outcome, AtMs: nowMs()})
	cutoff := nowMs() - 90*24*3600*1000
	kept := s.DB.Audit[:0]
	for _, a := range s.DB.Audit {
		if a.AtMs >= cutoff {
			kept = append(kept, a)
		}
	}
	s.DB.Audit = kept
}
