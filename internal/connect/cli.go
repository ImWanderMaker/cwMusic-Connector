// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) SetupDone() bool {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return s.store.DB.Instance.SetupDone
}

func (s *Server) RenewSetupCode() string {
	s.renewSetupCode()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setupCode
}

func openStoreForCLI(cfg Config) (*Store, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	if cfg.DBDriver == "json" {
		return OpenStore(filepath.Join(cfg.DataDir, "connect.json"))
	}
	dsn := cfg.DBDSN
	if cfg.DBDriver == "sqlite" && !strings.Contains(dsn, "?") {
		dsn = "file:" + dsn + "?_pragma=busy_timeout(5000)"
	}
	return OpenSQLStore(cfg.DBDriver, dsn)
}

// ResetAdminPassword는 터미널/Docker 복구 경로다(명세 7.5).
// OTP는 지우지 않는다.
func ResetAdminPassword(cfg Config, password string) error {
	if len(password) < 15 {
		return fmt.Errorf("비밀번호는 15자 이상이어야 해요")
	}
	store, err := openStoreForCLI(cfg)
	if err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.DB.Admin == nil {
		return fmt.Errorf("관리자 계정이 아직 없어요. 설치 마법사를 먼저 완료하세요")
	}
	store.DB.Admin.PasswordHash = hashPassword(password)
	store.auditLocked(store.DB.Admin.Username, "password_reset_cli", "ok")
	return store.SaveLocked()
}

func ResetAdminOTP(cfg Config) error {
	store, err := openStoreForCLI(cfg)
	if err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.DB.Admin == nil {
		return fmt.Errorf("관리자 계정이 아직 없어요")
	}
	store.DB.Admin.OTPEnabled = false
	store.DB.Admin.OTPSecret = ""
	store.DB.Admin.RecoveryHash = nil
	store.auditLocked(store.DB.Admin.Username, "otp_reset_cli", "ok")
	return store.SaveLocked()
}
