// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const Version = "0.1.0"

type Config struct {
	Addr          string
	DataDir       string
	BackupDir     string
	DBDriver      string
	DBDSN         string
	MusicURL      string
	MusicInternal string
	PublicURL     string
	TLSCert       string
	TLSKey        string
	AdminUser     string
	AdminPassword string
	TrustProxy    bool
}

func ConfigFromEnv() Config {
	get := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	dataDir := get("CONNECT_DATA_DIR", "./data")
	return Config{
		Addr:          get("CONNECT_ADDR", ":8080"),
		DataDir:       dataDir,
		BackupDir:     get("CONNECT_BACKUP_DIR", filepath.Join(dataDir, "backups")),
		DBDriver:      get("CONNECT_DB_DRIVER", "sqlite"),
		DBDSN:         get("CONNECT_DB_DSN", filepath.Join(dataDir, "connect.db")),
		MusicURL:      strings.TrimRight(os.Getenv("CONNECT_MUSIC_URL"), "/"),
		MusicInternal: strings.TrimRight(os.Getenv("CONNECT_MUSIC_INTERNAL_URL"), "/"),
		PublicURL:     strings.TrimRight(os.Getenv("CONNECT_PUBLIC_URL"), "/"),
		TLSCert:       os.Getenv("CONNECT_TLS_CERT"),
		TLSKey:        os.Getenv("CONNECT_TLS_KEY"),
		AdminUser:     os.Getenv("CONNECT_ADMIN_USER"),
		AdminPassword: os.Getenv("CONNECT_ADMIN_PASSWORD"),
		TrustProxy:    os.Getenv("CONNECT_TRUST_PROXY") == "1",
	}
}

type challenge struct {
	username, deviceID, salt string
	expiresMs                int64
}

type pairing struct {
	ID, DeviceID, DeviceName, PublicKey, PollHash string
	ExpiresMs                                     int64
	Status                                        string // 상태값: PENDING, APPROVED, CLAIMED, ACTIVE, DENIED, CANCELLED, EXPIRED
	AccountID, CanonicalName                      string
	Enc, Ciphertext, NonceHash                    string
}

type adminSession struct {
	csrf      string
	lastMs    int64
	createdMs int64
}

type Server struct {
	cfg   Config
	store *Store
	hub   *Hub
	start time.Time

	mu         sync.Mutex
	challenges map[string]*challenge
	pairings   map[string]*pairing
	adminSess  map[string]*adminSession
	rate       map[string][]int64
	loginFails map[string][]int64
	logs       []string
	setupCode  string
	setupExpMs int64
}

func NewServer(cfg Config) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.BackupDir, 0o700); err != nil {
		return nil, err
	}
	var store *Store
	var err error
	if cfg.DBDriver == "json" {
		store, err = OpenStore(filepath.Join(cfg.DataDir, "connect.json"))
	} else {
		dsn := cfg.DBDSN
		if cfg.DBDriver == "sqlite" && !strings.Contains(dsn, "?") {
			dsn = "file:" + dsn + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
		}
		store, err = OpenSQLStore(cfg.DBDriver, dsn)
	}
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: store, start: time.Now(),
		challenges: map[string]*challenge{}, pairings: map[string]*pairing{},
		adminSess: map[string]*adminSession{}, rate: map[string][]int64{},
		loginFails: map[string][]int64{}}
	s.hub = NewHub(s)

	store.mu.Lock()
	db := store.DB
	// 환경변수 사전구성(명세 7.3): 완전하고 유효한 조합일 때만 단계를 건너뛴다.
	if cfg.MusicURL != "" {
		db.Instance.MusicURL = cfg.MusicURL
	}
	if cfg.MusicInternal != "" {
		db.Instance.MusicInternal = cfg.MusicInternal
	}
	if db.Instance.MusicInternal == "" {
		db.Instance.MusicInternal = db.Instance.MusicURL
	}
	if cfg.PublicURL != "" {
		db.Instance.PublicURL = cfg.PublicURL
	}
	if db.Admin == nil && cfg.AdminUser != "" && len(cfg.AdminPassword) >= 15 {
		db.Admin = &Admin{Username: cfg.AdminUser, PasswordHash: hashPassword(cfg.AdminPassword)}
	}
	if db.Admin != nil && db.Instance.MusicURL != "" && !db.Instance.SetupDone {
		if err := s.testNavidrome(db.Instance.MusicInternal); err == nil {
			db.Instance.SetupDone = true
		}
	}
	// 재시작: 저장된 outputId는 이력일 뿐이다(명세 8.6).
	for _, p := range db.Playback {
		p.OutputID = ""
		p.Epoch++
	}
	_ = store.SaveLocked()
	setupDone := db.Instance.SetupDone
	store.mu.Unlock()

	if !setupDone {
		s.renewSetupCode()
	}
	go s.background()
	return s, nil
}

func (s *Server) renewSetupCode() {
	code := fmt.Sprintf("%06d", int(randBytes(3)[0])<<16|int(randBytes(1)[0])<<8)
	// 숫자 8자리 일회용 설치번호, 30분 유효(명세 7.11).
	n := 0
	for _, b := range randBytes(4) {
		n = n*256 + int(b)
		if n < 0 {
			n = -n
		}
	}
	code = fmt.Sprintf("%08d", n%100000000)
	s.mu.Lock()
	s.setupCode = code
	s.setupExpMs = nowMs() + 30*60*1000
	s.mu.Unlock()
	log.Printf("cwMusic Connect 설치 인증번호: %s (30분 유효)", code)
	_ = os.WriteFile(filepath.Join(s.cfg.DataDir, "setup-code.txt"),
		[]byte(code+"\n"+strconv.FormatInt(s.setupExpMs, 10)+"\n"), 0o600)
}

func (s *Server) checkSetupCode(code string) bool {
	// CLI로 갱신한 코드는 setup-code.txt에 들어가니 가져온다.
	if data, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "setup-code.txt")); err == nil {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) == 2 {
			if exp, err := strconv.ParseInt(lines[1], 10, 64); err == nil {
				s.mu.Lock()
				s.setupCode, s.setupExpMs = lines[0], exp
				s.mu.Unlock()
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setupCode != "" && code == s.setupCode && nowMs() < s.setupExpMs
}

func (s *Server) logf(format string, args ...interface{}) {
	line := time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...)
	log.Print(line)
	s.mu.Lock()
	s.logs = append(s.logs, line)
	if len(s.logs) > 500 {
		s.logs = s.logs[len(s.logs)-500:]
	}
	s.mu.Unlock()
}

func (s *Server) webhook(event, detail string) {
	s.store.mu.Lock()
	hookURL := s.store.DB.Settings.WebhookURL
	s.store.mu.Unlock()
	if hookURL == "" {
		return
	}
	go func() {
		body, _ := json.Marshal(map[string]string{"event": event, "detail": detail, "server": "cwMusic Connect"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", hookURL, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
}

// rateLimit: 키별로 시간 구간당 최대 이벤트 수.
func (s *Server) rateLimit(key string, max int, windowMs int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowMs()
	kept := s.rate[key][:0]
	for _, t := range s.rate[key] {
		if now-t < windowMs {
			kept = append(kept, t)
		}
	}
	if len(kept) >= max {
		s.rate[key] = kept
		return false
	}
	s.rate[key] = append(kept, now)
	return true
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "live"})
	})
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		s.store.mu.Lock()
		ready := s.store.DB.Instance.SetupDone
		s.store.mu.Unlock()
		if !ready {
			writeJSON(w, 503, map[string]string{"status": "setup-required"})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /v1/info", s.handleInfo)
	mux.HandleFunc("POST /v1/auth/challenges", s.handleChallenge)
	mux.HandleFunc("POST /v1/auth/sessions", s.handleSession)
	mux.HandleFunc("POST /v1/auth/refresh", s.handleRefresh)
	mux.HandleFunc("DELETE /v1/auth/session", s.auth(s.handleDeleteSession))
	mux.HandleFunc("PUT /v1/devices/{id}", s.auth(s.handlePutDevice))
	mux.HandleFunc("GET /v1/devices", s.auth(s.handleListDevices))
	mux.HandleFunc("PATCH /v1/devices/{id}", s.auth(s.handlePatchDevice))
	mux.HandleFunc("POST /v1/devices/{id}/logout", s.auth(s.handleDeviceLogout))
	mux.HandleFunc("POST /v1/devices/logout-others", s.auth(s.handleLogoutOthers))
	mux.HandleFunc("DELETE /v1/devices/{id}", s.auth(s.handleDeleteDevice))
	mux.HandleFunc("GET /v1/state", s.auth(s.handleState))
	mux.HandleFunc("GET /v1/queue", s.auth(s.handleQueue))
	mux.HandleFunc("GET /v1/settings", s.auth(s.handleGetSettings))
	mux.HandleFunc("PATCH /v1/settings", s.auth(s.handlePatchSettings))
	mux.HandleFunc("GET /v1/events", s.handleEvents)
	mux.HandleFunc("POST /v1/pairings", s.handlePairingCreate)
	mux.HandleFunc("GET /v1/pairings/{id}", s.auth(s.handlePairingGet))
	mux.HandleFunc("POST /v1/pairings/{id}/approve", s.auth(s.handlePairingApprove))
	mux.HandleFunc("POST /v1/pairings/{id}/deny", s.auth(s.handlePairingDeny))
	mux.HandleFunc("DELETE /v1/pairings/{id}", s.handlePairingCancel)
	mux.HandleFunc("POST /v1/pairings/{id}/claim", s.handlePairingClaim)
	mux.HandleFunc("POST /v1/pairings/{id}/complete", s.handlePairingComplete)
	// 관리자 / 설치 / 소스(AGPL: 관리자 권한 없이도 소스에 닿을 수 있어야 한다).
	mux.HandleFunc("GET /source", s.handleSource)
	mux.HandleFunc("GET /admin/", s.handleAdminPage)
	mux.HandleFunc("POST /admin/setup", s.handleSetup)
	mux.HandleFunc("POST /admin/login", s.handleAdminLogin)
	mux.HandleFunc("POST /admin/logout", s.adminAuth(s.handleAdminLogout))
	mux.HandleFunc("GET /admin/v1/dashboard", s.adminAuth(s.handleDashboard))
	mux.HandleFunc("GET /admin/v1/devices", s.adminAuth(s.handleAdminDevices))
	mux.HandleFunc("POST /admin/v1/devices/disconnect", s.adminAuth(s.handleAdminDisconnect))
	mux.HandleFunc("POST /admin/v1/settings", s.adminAuth(s.handleAdminSettings))
	mux.HandleFunc("POST /admin/v1/music", s.adminAuth(s.handleAdminMusic))
	mux.HandleFunc("POST /admin/v1/music/test", s.adminAuth(s.handleAdminMusicTest))
	mux.HandleFunc("POST /admin/v1/password", s.adminAuth(s.handleAdminPassword))
	mux.HandleFunc("POST /admin/v1/otp/enable", s.adminAuth(s.handleAdminOTPEnable))
	mux.HandleFunc("POST /admin/v1/otp/disable", s.adminAuth(s.handleAdminOTPDisable))
	mux.HandleFunc("GET /admin/v1/logs", s.adminAuth(s.handleAdminLogs))
	mux.HandleFunc("GET /admin/v1/backup", s.adminAuth(s.handleAdminBackup))
	mux.HandleFunc("POST /admin/v1/restore", s.adminAuth(s.handleAdminRestore))
	mux.HandleFunc("GET /admin/v1/update", s.adminAuth(s.handleAdminUpdate))
	mux.HandleFunc("GET /admin/v1/audit", s.adminAuth(s.handleAdminAudit))
	mux.HandleFunc("POST /admin/v1/account/reset", s.adminAuth(s.handleAdminAccountReset))
	return mux
}

func (s *Server) ListenAndServe() error {
	srv := &http.Server{Addr: s.cfg.Addr, Handler: s.Handler(),
		ReadHeaderTimeout: 10 * time.Second}
	if s.cfg.TLSCert != "" && s.cfg.TLSKey != "" {
		s.logf("cwMusic Connect %s HTTPS %s", Version, s.cfg.Addr)
		return srv.ListenAndServeTLS(s.cfg.TLSCert, s.cfg.TLSKey)
	}
	s.logf("cwMusic Connect %s HTTP %s (리버스 프록시 HTTPS 권장)", Version, s.cfg.Addr)
	return srv.ListenAndServe()
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	db := s.store.DB
	info := map[string]interface{}{
		"instanceId":     db.Instance.ID,
		"publicMusicUrl": db.Instance.MusicURL,
		"protocolMajors": []int{1},
		"features": map[string]bool{
			"tvPairing": db.Settings.TVPairing, "settingsSync": true,
			"queue": true, "transfer": true,
		},
		"serverTimeMs": nowMs(),
		"version":      Version,
		"sourceUrl":    db.Settings.SourceURL,
	}
	s.store.mu.Unlock()
	writeJSON(w, 200, info)
}

func (s *Server) handleSource(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	src := s.store.DB.Settings.SourceURL
	s.store.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, "<!doctype html><title>cwMusic Connect 소스</title><h1>cwMusic Connect %s</h1><p>AGPL-3.0-only. 대응 소스: <a href=%q>%s</a></p>", Version, src, src)
}

// ---- Navidrome 확인(계약 8.2.1) ----

func (s *Server) testNavidrome(base string) error {
	if base == "" {
		return fmt.Errorf("empty music url")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/rest/ping.view?v=1.16.1&c=cwMusicConnect&f=json", nil)
	if err != nil {
		return err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// Subsonic 형태의 응답이면 인증 오류라도 도달 가능하다는 증거다.
	if !strings.Contains(string(body), "subsonic-response") {
		return fmt.Errorf("not a Navidrome/Subsonic response (HTTP %d)", resp.StatusCode)
	}
	return nil
}

// verifyProof는 정규 사용자명을 반환한다. t/s는 한 번만 쓰고 저장·기록하지 않는다.
func (s *Server) verifyProof(username, t, salt string) (string, error) {
	s.store.mu.Lock()
	base := s.store.DB.Instance.MusicInternal
	s.store.mu.Unlock()
	if base == "" {
		return "", fmt.Errorf("music server not configured")
	}
	form := url.Values{
		"u": {username}, "username": {username}, "t": {t}, "s": {salt},
		"v": {"1.16.1"}, "c": {"cwMusicConnect"}, "f": {"json"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/rest/getUser.view",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var parsed struct {
		Subsonic struct {
			Status string `json:"status"`
			User   struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"subsonic-response"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", err
	}
	if resp.StatusCode != 200 || parsed.Subsonic.Status != "ok" ||
		!strings.EqualFold(parsed.Subsonic.User.Username, username) {
		return "", fmt.Errorf("auth rejected")
	}
	return parsed.Subsonic.User.Username, nil
}

// ---- Player 인증 ----

type authCtx struct {
	accountID, deviceID, sessionID, canonical string
}

type authHandler func(http.ResponseWriter, *http.Request, *authCtx)

func (s *Server) lookupSession(access string) *authCtx {
	if access == "" {
		return nil
	}
	h := hashToken(access)
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	for _, ses := range s.store.DB.Sessions {
		if ses.AccessHash == h && ses.RevokedMs == 0 {
			if nowMs() > ses.ExpiresMs {
				return &authCtx{sessionID: "expired"}
			}
			acc := s.store.DB.Accounts[ses.AccountID]
			name := ""
			if acc != nil {
				name = acc.CanonicalName
			}
			return &authCtx{accountID: ses.AccountID, deviceID: ses.DeviceID, sessionID: ses.ID, canonical: name}
		}
	}
	return nil
}

func (s *Server) auth(next authHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		ctx := s.lookupSession(token)
		if ctx == nil {
			writeErr(w, 401, "SESSION_REVOKED")
			return
		}
		if ctx.sessionID == "expired" {
			writeErr(w, 401, "AUTH_EXPIRED")
			return
		}
		next(w, r, ctx)
	}
}

func (s *Server) accountLocked(canonical string) *Account {
	// 계정 맵의 키는 계정 ID이고, 정규 이름은 인스턴스 안에서 유일하다.
	for _, a := range s.store.DB.Accounts {
		if a.CanonicalName == canonical {
			return a
		}
	}
	a := &Account{ID: newUUID(), CanonicalName: canonical}
	s.store.DB.Accounts[a.ID] = a
	return a
}

func (s *Server) issueSessionLocked(acc *Account, deviceID string) map[string]interface{} {
	access, refresh := randToken(), randToken()
	ses := &Session{ID: newUUID(), AccountID: acc.ID, DeviceID: deviceID,
		FamilyID: newUUID(), AccessHash: hashToken(access), RefreshHash: hashToken(refresh),
		ExpiresMs: nowMs() + 15*60*1000, ActiveMs: nowMs()}
	s.store.DB.Sessions[ses.ID] = ses
	return map[string]interface{}{
		"sessionId": ses.ID, "accessToken": access, "refreshToken": refresh,
		"expiresAtMs": ses.ExpiresMs, "refreshExpiresAtMs": ses.ActiveMs + 30*24*3600*1000,
		"canonicalName": acc.CanonicalName,
	}
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		DeviceID string `json:"deviceId"`
	}
	if !decodeJSON(r, &body) || body.Username == "" || !isUUID(body.DeviceID) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	if !s.rateLimit("challenge:"+s.clientIP(r)+":"+body.Username, 20, 60*1000) {
		writeErr(w, 429, "RATE_LIMITED")
		return
	}
	s.store.mu.Lock()
	setup := s.store.DB.Instance.SetupDone
	s.store.mu.Unlock()
	if !setup {
		writeErr(w, 503, "CONNECT_UNAVAILABLE")
		return
	}
	id := newUUID()
	salt := hex.EncodeToString(randBytes(16))
	exp := nowMs() + 60*1000
	s.mu.Lock()
	s.challenges[id] = &challenge{username: body.Username, deviceID: body.DeviceID, salt: salt, expiresMs: exp}
	s.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]interface{}{"challengeId": id, "salt": salt, "expiresAtMs": exp})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChallengeID string `json:"challengeId"`
		DeviceID    string `json:"deviceId"`
		T           string `json:"t"`
	}
	if !decodeJSON(r, &body) || !isUUID(body.ChallengeID) || !isUUID(body.DeviceID) || len(body.T) != 32 {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	if !s.rateLimit("session:"+s.clientIP(r), 20, 60*1000) {
		writeErr(w, 429, "RATE_LIMITED")
		return
	}
	s.mu.Lock()
	ch := s.challenges[body.ChallengeID]
	delete(s.challenges, body.ChallengeID) // 원자적으로 한 번만 소비
	s.mu.Unlock()
	if ch == nil || ch.deviceID != body.DeviceID || nowMs() > ch.expiresMs {
		writeErr(w, 401, "AUTH_INVALID")
		return
	}
	canonical, err := s.verifyProof(ch.username, body.T, ch.salt)
	if err != nil {
		if strings.Contains(err.Error(), "rejected") {
			writeErr(w, 401, "AUTH_INVALID")
		} else {
			writeErr(w, 503, "MUSIC_UNAVAILABLE")
		}
		return
	}
	s.store.mu.Lock()
	acc := s.accountLocked(canonical)
	out := s.issueSessionLocked(acc, body.DeviceID)
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, out)
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RefreshToken string `json:"refreshToken"`
		DeviceID     string `json:"deviceId"`
	}
	if !decodeJSON(r, &body) || body.RefreshToken == "" || !isUUID(body.DeviceID) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	h := hashToken(body.RefreshToken)
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	for _, ses := range s.store.DB.Sessions {
		// 회전된 토큰을 재사용하면 계열 전체를 폐기한다(명세 8.2).
		for _, prev := range ses.PrevRefresh {
			if prev == h {
				for _, other := range s.store.DB.Sessions {
					if other.FamilyID == ses.FamilyID {
						other.RevokedMs = nowMs()
					}
				}
				_ = s.store.SaveLocked()
				writeErr(w, 401, "SESSION_REVOKED")
				return
			}
		}
		if ses.RefreshHash == h && ses.DeviceID == body.DeviceID && ses.RevokedMs == 0 {
			if nowMs()-ses.ActiveMs > 30*24*3600*1000 {
				ses.RevokedMs = nowMs()
				_ = s.store.SaveLocked()
				writeErr(w, 401, "SESSION_REVOKED")
				return
			}
			access, refresh := randToken(), randToken()
			ses.PrevRefresh = append(ses.PrevRefresh, ses.RefreshHash)
			ses.AccessHash, ses.RefreshHash = hashToken(access), hashToken(refresh)
			ses.ExpiresMs = nowMs() + 15*60*1000
			acc := s.store.DB.Accounts[ses.AccountID]
			name := ""
			if acc != nil {
				name = acc.CanonicalName
			}
			_ = s.store.SaveLocked()
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 200, map[string]interface{}{
				"sessionId": ses.ID, "accessToken": access, "refreshToken": refresh,
				"expiresAtMs": ses.ExpiresMs, "refreshExpiresAtMs": ses.ActiveMs + 30*24*3600*1000,
				"canonicalName": name,
			})
			return
		}
	}
	writeErr(w, 401, "SESSION_REVOKED")
}

func (s *Server) revokeSessionsLocked(accountID, deviceID string, exceptSession string) {
	for _, ses := range s.store.DB.Sessions {
		if ses.AccountID != accountID {
			continue
		}
		if deviceID != "" && ses.DeviceID != deviceID {
			continue
		}
		if exceptSession != "" && ses.ID == exceptSession {
			continue
		}
		if ses.RevokedMs == 0 {
			ses.RevokedMs = nowMs()
		}
	}
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	s.store.mu.Lock()
	if ses := s.store.DB.Sessions[ctx.sessionID]; ses != nil {
		ses.RevokedMs = nowMs()
	}
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.disconnect(ctx.accountID, ctx.deviceID, 4403)
	w.WriteHeader(204)
}

// ---- 기기 / 상태 / 대기열 / 설정 ----

func deviceKey(acc, dev string) string { return acc + "|" + dev }

func (s *Server) playbackLocked(accID string) *Playback {
	p := s.store.DB.Playback[accID]
	if p == nil {
		p = &Playback{AccountID: accID, Epoch: 1}
		s.store.DB.Playback[accID] = p
	}
	return p
}

func (s *Server) handlePutDevice(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	id := r.PathValue("id")
	if !isUUID(id) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	var body struct {
		Name         string          `json:"name"`
		Model        string          `json:"model"`
		Platform     string          `json:"platform"`
		AppVersion   string          `json:"appVersion"`
		Capabilities json.RawMessage `json:"capabilities"`
	}
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	key := deviceKey(ctx.accountID, id)
	existing := s.store.DB.Devices[key]
	if existing == nil && s.store.DB.Settings.DeviceLimit > 0 {
		count := 0
		for _, d := range s.store.DB.Devices {
			if d.AccountID == ctx.accountID {
				count++
			}
		}
		if count >= s.store.DB.Settings.DeviceLimit {
			s.store.mu.Unlock()
			writeErr(w, 403, "FORBIDDEN")
			return
		}
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = body.Model
	}
	dev := &Device{AccountID: ctx.accountID, DeviceID: id, Name: name, Model: body.Model,
		Platform: body.Platform, AppVer: body.AppVersion, Caps: body.Capabilities, LastSeenMs: nowMs()}
	s.store.DB.Devices[key] = dev
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.broadcastState(ctx.accountID)
	writeJSON(w, 200, s.deviceJSON(ctx.accountID, dev))
}

func (s *Server) deviceJSON(accID string, d *Device) map[string]interface{} {
	online := s.hub.isOnline(accID, d.DeviceID)
	s.store.mu.Lock()
	p := s.store.DB.Playback[accID]
	isOutput := p != nil && p.OutputID == d.DeviceID && online
	s.store.mu.Unlock()
	return map[string]interface{}{
		"deviceId": d.DeviceID, "name": d.Name, "model": d.Model,
		"platform": d.Platform, "appVersion": d.AppVer,
		"lastSeenMs": d.LastSeenMs, "online": online, "isOutput": isOutput,
	}
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	scope := r.URL.Query().Get("scope")
	s.store.mu.Lock()
	var devs []*Device
	for _, d := range s.store.DB.Devices {
		if d.AccountID == ctx.accountID {
			devs = append(devs, d)
		}
	}
	s.store.mu.Unlock()
	sort.Slice(devs, func(i, j int) bool { return devs[i].Name < devs[j].Name })
	out := []map[string]interface{}{}
	for _, d := range devs {
		j := s.deviceJSON(ctx.accountID, d)
		if scope == "online" && j["online"] != true {
			continue
		}
		out = append(out, j)
	}
	writeJSON(w, 200, map[string]interface{}{"devices": out})
}

func (s *Server) ownDevice(w http.ResponseWriter, ctx *authCtx, id string) *Device {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	d := s.store.DB.Devices[deviceKey(ctx.accountID, id)]
	if d == nil {
		writeErr(w, 404, "NOT_FOUND")
	}
	return d
}

func (s *Server) handlePatchDevice(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	var body struct {
		Name string `json:"name"`
	}
	if !decodeJSON(r, &body) || strings.TrimSpace(body.Name) == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	id := r.PathValue("id")
	s.store.mu.Lock()
	d := s.store.DB.Devices[deviceKey(ctx.accountID, id)]
	if d == nil {
		s.store.mu.Unlock()
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	d.Name = strings.TrimSpace(body.Name)
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.broadcastState(ctx.accountID)
	writeJSON(w, 200, s.deviceJSON(ctx.accountID, d))
}

func (s *Server) handleDeviceLogout(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	id := r.PathValue("id")
	if s.ownDevice(w, ctx, id) == nil {
		return
	}
	s.store.mu.Lock()
	s.revokeSessionsLocked(ctx.accountID, id, "")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.disconnect(ctx.accountID, id, 4403)
	w.WriteHeader(204)
}

func (s *Server) handleLogoutOthers(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	s.store.mu.Lock()
	for _, ses := range s.store.DB.Sessions {
		if ses.AccountID == ctx.accountID && ses.DeviceID != ctx.deviceID && ses.RevokedMs == 0 {
			ses.RevokedMs = nowMs()
		}
	}
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.disconnectOthers(ctx.accountID, ctx.deviceID, 4403)
	w.WriteHeader(204)
}

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	id := r.PathValue("id")
	s.store.mu.Lock()
	if s.store.DB.Devices[deviceKey(ctx.accountID, id)] == nil {
		s.store.mu.Unlock()
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	delete(s.store.DB.Devices, deviceKey(ctx.accountID, id))
	s.revokeSessionsLocked(ctx.accountID, id, "")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.disconnect(ctx.accountID, id, 4403)
	s.hub.broadcastState(ctx.accountID)
	w.WriteHeader(204)
}

func (s *Server) snapshotLocked(accID string) map[string]interface{} {
	p := s.playbackLocked(accID)
	var playback interface{}
	if len(p.StateJSON) > 0 {
		_ = json.Unmarshal(p.StateJSON, &playback)
	}
	var outputID interface{}
	if p.OutputID != "" && s.hub.isOnline(accID, p.OutputID) {
		outputID = p.OutputID
	}
	return map[string]interface{}{
		"epoch": p.Epoch, "seq": p.Seq, "outputId": outputID,
		"outputRev": p.OutputRev, "queueRev": p.QueueRev, "settingsRev": p.SettingsRev,
		"playback": playback,
	}
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	s.store.mu.Lock()
	snap := s.snapshotLocked(ctx.accountID)
	s.store.mu.Unlock()
	snap["devices"] = s.hub.deviceList(ctx.accountID)
	writeJSON(w, 200, snap)
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	q := r.URL.Query()
	rev, _ := strconv.ParseInt(q.Get("rev"), 10, 64)
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	if offset < 0 {
		offset = 0
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	p := s.playbackLocked(ctx.accountID)
	if q.Get("rev") != "" && rev != p.QueueRev {
		writeJSON(w, 409, map[string]interface{}{"code": "STALE_REV", "queueRev": p.QueueRev})
		return
	}
	items := s.store.DB.Queues[ctx.accountID]
	total := len(items)
	page := []QueueItem{}
	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		page = items[offset:end]
	}
	writeJSON(w, 200, map[string]interface{}{"rev": p.QueueRev, "total": total, "items": page})
}

var sharedSettingKeys = map[string]bool{
	"playbackMode": true, "autoSelect": true, "previousButton": true,
	"eqPresets": true, "theme": true, "accentColor": true,
	"homeLayout": true, "lyrics": true, "search": true,
	"gapless": true, "replayGain": true, "shuffleDefault": true, "repeatDefault": true,
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	p := s.playbackLocked(ctx.accountID)
	items := []map[string]interface{}{}
	for _, pr := range s.store.DB.Prefs[ctx.accountID] {
		items = append(items, map[string]interface{}{
			"key": pr.Key, "value": pr.Value, "changedAtMs": pr.ChangedMs,
			"deviceId": pr.DeviceID, "counter": pr.Counter,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i]["key"].(string) < items[j]["key"].(string) })
	writeJSON(w, 200, map[string]interface{}{"rev": p.SettingsRev, "items": items})
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	var body struct {
		BaseRev int64 `json:"baseRev"`
		Changes []struct {
			Key       string          `json:"key"`
			Value     json.RawMessage `json:"value"`
			ChangedMs int64           `json:"changedAtMs"`
			Counter   int64           `json:"counter"`
		} `json:"changes"`
	}
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	p := s.playbackLocked(ctx.accountID)
	if s.store.DB.Prefs[ctx.accountID] == nil {
		s.store.DB.Prefs[ctx.accountID] = map[string]*Pref{}
	}
	applied := []string{}
	conflicts := []string{}
	for _, ch := range body.Changes {
		if !sharedSettingKeys[ch.Key] {
			conflicts = append(conflicts, ch.Key)
			continue
		}
		changed := ch.ChangedMs
		if changed == 0 {
			changed = nowMs()
		}
		cur := s.store.DB.Prefs[ctx.accountID][ch.Key]
		// 가장 최근 변경이 이기고, 동률이면 deviceId, 그다음 카운터 순으로 정한다(명세 8.5).
		if cur == nil || changed > cur.ChangedMs ||
			(changed == cur.ChangedMs && (ctx.deviceID > cur.DeviceID ||
				(ctx.deviceID == cur.DeviceID && ch.Counter > cur.Counter))) {
			s.store.DB.Prefs[ctx.accountID][ch.Key] = &Pref{
				Key: ch.Key, Value: ch.Value, ChangedMs: changed,
				DeviceID: ctx.deviceID, Counter: ch.Counter,
			}
			applied = append(applied, ch.Key)
		} else {
			conflicts = append(conflicts, ch.Key)
		}
	}
	if len(applied) > 0 {
		p.SettingsRev++
		p.Seq++
	}
	rev := p.SettingsRev
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	if len(applied) > 0 {
		s.hub.broadcastState(ctx.accountID)
	}
	writeJSON(w, 200, map[string]interface{}{
		"rev": rev, "applied": applied, "conflicts": conflicts,
	})
}

// ---- TV 페어링(계약 8.3.1, 관리자 설정으로 켜고 끈다) ----

func (s *Server) pairingByID(id string) *pairing {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pairings[id]
	if p != nil && nowMs() > p.ExpiresMs && p.Status != "ACTIVE" {
		p.Status = "EXPIRED"
	}
	return p
}

func (s *Server) handlePairingCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceID   string `json:"deviceId"`
		DeviceName string `json:"deviceName"`
		PublicKey  string `json:"publicKey"`
	}
	if !decodeJSON(r, &body) || !isUUID(body.DeviceID) || body.PublicKey == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	if !s.rateLimit("pairing:"+s.clientIP(r), 10, 60*1000) {
		writeErr(w, 429, "RATE_LIMITED")
		return
	}
	poll := randToken()
	p := &pairing{ID: newUUID(), DeviceID: body.DeviceID, DeviceName: body.DeviceName,
		PublicKey: body.PublicKey, PollHash: hashToken(poll),
		ExpiresMs: nowMs() + 5*60*1000, Status: "PENDING"}
	s.mu.Lock()
	s.pairings[p.ID] = p
	s.mu.Unlock()
	writeJSON(w, 201, map[string]interface{}{
		"pairingId": p.ID, "pollSecret": poll, "expiresAtMs": p.ExpiresMs, "intervalMs": 5000,
	})
}

func keyFingerprint(publicKeyB64 string) string {
	raw, err := base64RawURLDecode(publicKeyB64)
	if err != nil {
		raw = []byte(publicKeyB64)
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func base64RawURLDecode(s string) ([]byte, error) {
	return base64RawURL.DecodeString(s)
}

func (s *Server) handlePairingGet(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	p := s.pairingByID(r.PathValue("id"))
	if p == nil {
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	if p.Status == "EXPIRED" {
		writeErr(w, 410, "PAIRING_EXPIRED")
		return
	}
	s.store.mu.Lock()
	instanceID := s.store.DB.Instance.ID
	s.store.mu.Unlock()
	fp := keyFingerprint(p.PublicKey)
	codeHash := sha256.Sum256([]byte(instanceID + "." + p.ID + "." + fp))
	writeJSON(w, 200, map[string]interface{}{
		"pairingId": p.ID, "deviceId": p.DeviceID, "deviceName": p.DeviceName,
		"publicKey": p.PublicKey, "keyFingerprint": fp,
		"confirmCode": hex.EncodeToString(codeHash[:])[:6],
		"expiresAtMs": p.ExpiresMs, "status": p.Status,
	})
}

func (s *Server) handlePairingApprove(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	var body struct {
		Enc        string `json:"enc"`
		Ciphertext string `json:"ciphertext"`
		NonceHash  string `json:"nonceHash"`
	}
	if !decodeJSON(r, &body) || body.Enc == "" || body.Ciphertext == "" || body.NonceHash == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.mu.Lock()
	p := s.pairings[r.PathValue("id")]
	if p == nil || p.Status != "PENDING" || nowMs() > p.ExpiresMs {
		s.mu.Unlock()
		writeErr(w, 409, "PAIRING_CONSUMED")
		return
	}
	p.Status = "APPROVED"
	p.AccountID, p.CanonicalName = ctx.accountID, ctx.canonical
	p.Enc, p.Ciphertext, p.NonceHash = body.Enc, body.Ciphertext, body.NonceHash
	s.mu.Unlock()
	w.WriteHeader(204)
}

func (s *Server) handlePairingDeny(w http.ResponseWriter, r *http.Request, ctx *authCtx) {
	s.mu.Lock()
	if p := s.pairings[r.PathValue("id")]; p != nil && p.Status == "PENDING" {
		p.Status = "DENIED"
	}
	s.mu.Unlock()
	w.WriteHeader(204)
}

func (s *Server) pairingAuth(w http.ResponseWriter, r *http.Request) *pairing {
	secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Pairing ")
	p := s.pairingByID(r.PathValue("id"))
	if p == nil || hashToken(secret) != p.PollHash {
		writeErr(w, 401, "AUTH_INVALID")
		return nil
	}
	return p
}

func (s *Server) handlePairingCancel(w http.ResponseWriter, r *http.Request) {
	p := s.pairingAuth(w, r)
	if p == nil {
		return
	}
	s.mu.Lock()
	p.Status = "CANCELLED"
	p.Enc, p.Ciphertext = "", ""
	s.mu.Unlock()
	w.WriteHeader(204)
}

func (s *Server) handlePairingClaim(w http.ResponseWriter, r *http.Request) {
	p := s.pairingAuth(w, r)
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p.Status {
	case "PENDING":
		writeJSON(w, 202, map[string]string{"status": "PENDING"})
	case "APPROVED":
		p.Status = "CLAIMED"
		writeJSON(w, 200, map[string]string{"enc": p.Enc, "ciphertext": p.Ciphertext})
	case "DENIED":
		writeErr(w, 403, "PAIRING_DENIED")
	case "EXPIRED":
		writeErr(w, 410, "PAIRING_EXPIRED")
	default:
		writeErr(w, 409, "PAIRING_CONSUMED")
	}
}

func (s *Server) handlePairingComplete(w http.ResponseWriter, r *http.Request) {
	p := s.pairingAuth(w, r)
	if p == nil {
		return
	}
	var body struct {
		DeviceID      string `json:"deviceId"`
		ClaimNonce    string `json:"claimNonce"`
		CanonicalName string `json:"canonicalName"`
	}
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	nonceRaw, err := base64RawURLDecode(body.ClaimNonce)
	if err != nil {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	nonceHash := sha256.Sum256(nonceRaw)
	s.mu.Lock()
	ok := p.Status == "CLAIMED" && p.DeviceID == body.DeviceID &&
		p.CanonicalName == body.CanonicalName &&
		hex.EncodeToString(nonceHash[:]) == strings.ToLower(p.NonceHash) &&
		nowMs() <= p.ExpiresMs
	if ok {
		p.Status = "ACTIVE"
		p.Enc, p.Ciphertext, p.NonceHash = "", "", ""
	}
	accID, canonical, deviceID := p.AccountID, p.CanonicalName, p.DeviceID
	s.mu.Unlock()
	if !ok {
		writeErr(w, 401, "AUTH_INVALID")
		return
	}
	s.store.mu.Lock()
	acc := s.store.DB.Accounts[accID]
	if acc == nil {
		acc = s.accountLocked(canonical)
	}
	out := s.issueSessionLocked(acc, deviceID)
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, out)
}

// ---- 백그라운드: 백업, 정리, 감사 이력 가지치기 ----

func (s *Server) background() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	lastBackupDay := ""
	for range ticker.C {
		now := time.Now()
		s.store.mu.Lock()
		settings := s.store.DB.Settings
		// 미접속 기기 정리(명세 7.6).
		if settings.InactiveDays > 0 {
			cutoff := nowMs() - int64(settings.InactiveDays)*24*3600*1000
			for key, d := range s.store.DB.Devices {
				if d.LastSeenMs < cutoff && !s.hub.isOnline(d.AccountID, d.DeviceID) {
					delete(s.store.DB.Devices, key)
				}
			}
		}
		_ = s.store.SaveLocked()
		s.store.mu.Unlock()

		day := now.Format("2006-01-02")
		if settings.BackupEnabled && now.Hour() == settings.BackupHour && lastBackupDay != day {
			lastBackupDay = day
			if _, err := s.makeBackup(); err != nil {
				s.logf("자동 백업 실패: %v", err)
				s.webhook("backup_failed", "자동 백업에 실패했어요")
			} else {
				s.pruneBackups(settings.BackupKeepDays)
			}
		}
	}
}

func (s *Server) makeBackup() (string, error) {
	s.store.mu.Lock()
	data, err := json.Marshal(s.store.DB)
	s.store.mu.Unlock()
	if err != nil {
		return "", err
	}
	name := "connect-backup-" + time.Now().Format("20060102-150405") + ".json.gz"
	path := filepath.Join(s.cfg.BackupDir, name)
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	if _, err := gz.Write(data); err != nil {
		return "", err
	}
	return path, gz.Close()
}

func (s *Server) pruneBackups(keepDays int) {
	if keepDays <= 0 {
		return
	}
	entries, _ := os.ReadDir(s.cfg.BackupDir)
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(s.cfg.BackupDir, e.Name()))
		}
	}
}

var _ = runtime.NumCPU
var _ = template.HTMLEscapeString
var _ = base32.StdEncoding
