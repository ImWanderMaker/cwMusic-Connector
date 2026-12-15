// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"compress/gzip"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const adminPage = `<!doctype html><html lang="ko"><head><meta charset="utf-8">
<title>cwMusic Connect 관리자</title>
<style>body{font-family:sans-serif;max-width:760px;margin:40px auto;padding:0 16px;background:#111;color:#eee}
input,button,select{padding:8px;margin:4px 0;width:100%%;box-sizing:border-box}
button{background:#f60;color:#fff;border:0;cursor:pointer}pre{background:#222;padding:12px;overflow:auto}
.card{background:#1c1c1c;padding:16px;margin:16px 0;border-radius:8px}</style></head><body>
<h1>cwMusic Connect</h1><div id="app">불러오는 중…</div>
<script>
const app=document.getElementById('app');
async function j(url,opt){const r=await fetch(url,opt);const t=await r.text();try{return{r,d:JSON.parse(t)}}catch(e){return{r,d:t}}}
function form(id,fields,btn){return '<form id="'+id+'">'+fields.map(f=>'<label>'+f[1]+'<input name="'+f[0]+'" type="'+(f[2]||'text')+'" required></label>').join('')+'<button>'+btn+'</button></form>'}
async function boot(){
 const {r,d}=await j('/admin/v1/dashboard');
 if(r.ok){app.innerHTML='<div class="card"><h2>대시보드</h2><pre>'+JSON.stringify(d,null,2)+'</pre></div>'
  +'<div class="card"><h2>기기</h2><pre id="devs"></pre></div>'
  +'<div class="card"><h2>Navidrome 주소</h2>'+form('music',[['musicUrl','공개 주소'],['musicInternal','내부 주소(비우면 공개 주소)']],'저장')+'</div>'
  +'<div class="card"><h2>비밀번호 변경</h2>'+form('pw',[['current','현재 비밀번호','password'],['next','새 비밀번호(15자 이상)','password']],'변경')+'</div>'
  +'<div class="card"><button onclick="location=\'/admin/v1/backup\'">백업 다운로드</button>'
  +'<button onclick="fetch(\'/admin/logout\',{method:\'POST\'}).then(()=>location.reload())">로그아웃</button></div>';
  const dev=await j('/admin/v1/devices');document.getElementById('devs').textContent=JSON.stringify(dev.d,null,2);
  bind('music','/admin/v1/music');bind('pw','/admin/v1/password');return;}
 const info=await j('/v1/info');
 app.innerHTML='<div class="card"><h2>설치 마법사</h2><p>서버 로그의 설치 인증번호가 필요해요. 이미 설치했다면 아래 로그인하세요.</p>'
 +form('setup',[['code','설치 인증번호'],['username','관리자 아이디'],['password','관리자 비밀번호(15자 이상)','password'],['musicUrl','Navidrome 공개 주소'],['musicInternal','Navidrome 내부 주소(선택)']],'설치 완료')+'</div>'
 +'<div class="card"><h2>관리자 로그인</h2>'+form('login',[['username','아이디'],['password','비밀번호','password'],['otp','OTP(활성화한 경우)']],'로그인')+'</div>';
 document.getElementById('setup').onsubmit=async e=>{e.preventDefault();const f=new FormData(e.target);
  const {r,d}=await j('/admin/setup',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(Object.fromEntries(f))});
  alert(r.ok?'설치 완료':JSON.stringify(d));if(r.ok)location.reload();};
 document.getElementById('login').onsubmit=async e=>{e.preventDefault();const f=new FormData(e.target);
  const {r,d}=await j('/admin/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(Object.fromEntries(f))});
  if(r.ok)location.reload();else alert(JSON.stringify(d));};
}
function bind(id,url){document.getElementById(id).onsubmit=async e=>{e.preventDefault();const f=new FormData(e.target);
 const {r,d}=await j(url,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(Object.fromEntries(f))});
 alert(r.ok?'완료':JSON.stringify(d));if(r.ok)location.reload();};}
boot();
</script></body></html>`

func (s *Server) adminIPAllowed(r *http.Request) bool {
	s.store.mu.Lock()
	allow := s.store.DB.Settings.AdminAllowIPs
	s.store.mu.Unlock()
	if len(allow) == 0 {
		return true
	}
	ip := net.ParseIP(s.clientIP(r))
	for _, a := range allow {
		if a == s.clientIP(r) {
			return true
		}
		if _, cidr, err := net.ParseCIDR(a); err == nil && ip != nil && cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if !s.adminIPAllowed(r) {
		writeErr(w, 403, "FORBIDDEN")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, adminPage)
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !s.adminIPAllowed(r) {
		writeErr(w, 403, "FORBIDDEN")
		return
	}
	var body struct {
		Code          string `json:"code"`
		Username      string `json:"username"`
		Password      string `json:"password"`
		MusicURL      string `json:"musicUrl"`
		MusicInternal string `json:"musicInternal"`
	}
	if !decodeJSON(r, &body) || body.Username == "" || body.MusicURL == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	if len(body.Password) < 15 {
		writeJSON(w, 400, map[string]string{"code": "INVALID_PAYLOAD", "message": "비밀번호는 15자 이상이어야 해요"})
		return
	}
	s.store.mu.Lock()
	already := s.store.DB.Instance.SetupDone
	s.store.mu.Unlock()
	if already {
		writeErr(w, 409, "FORBIDDEN")
		return
	}
	if !s.checkSetupCode(body.Code) {
		writeErr(w, 401, "AUTH_INVALID")
		return
	}
	musicURL := strings.TrimRight(body.MusicURL, "/")
	internal := strings.TrimRight(body.MusicInternal, "/")
	if internal == "" {
		internal = musicURL
	}
	if err := s.testNavidrome(internal); err != nil {
		writeJSON(w, 503, map[string]string{"code": "MUSIC_UNAVAILABLE", "message": err.Error()})
		return
	}
	s.store.mu.Lock()
	s.store.DB.Admin = &Admin{Username: body.Username, PasswordHash: hashPassword(body.Password)}
	s.store.DB.Instance.MusicURL = musicURL
	s.store.DB.Instance.MusicInternal = internal
	s.store.DB.Instance.SetupDone = true
	s.store.auditLocked(body.Username, "setup", "ok")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.mu.Lock()
	s.setupCode = ""
	s.mu.Unlock()
	_ = os.Remove(filepath.Join(s.cfg.DataDir, "setup-code.txt"))
	s.setAdminCookie(w)
	writeJSON(w, 201, map[string]string{"status": "installed"})
}

func (s *Server) setAdminCookie(w http.ResponseWriter) {
	token := randToken()
	s.mu.Lock()
	s.adminSess[hashToken(token)] = &adminSession{csrf: randToken(), lastMs: nowMs(), createdMs: nowMs()}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "connect_admin", Value: token, Path: "/admin",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.cfg.TLSCert != ""})
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !s.adminIPAllowed(r) {
		writeErr(w, 403, "FORBIDDEN")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		OTP      string `json:"otp"`
	}
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	key := s.clientIP(r) + "|" + body.Username
	s.mu.Lock()
	fails := s.loginFails[key]
	recent := fails[:0]
	for _, t := range fails {
		if nowMs()-t < 15*60*1000 {
			recent = append(recent, t)
		}
	}
	s.loginFails[key] = recent
	locked := len(recent) >= 5
	s.mu.Unlock()
	if locked {
		writeErr(w, 429, "RATE_LIMITED")
		return
	}
	s.store.mu.Lock()
	admin := s.store.DB.Admin
	s.store.mu.Unlock()
	ok := admin != nil && admin.Username == body.Username && verifyPassword(body.Password, admin.PasswordHash)
	if ok && admin.OTPEnabled {
		ok = verifyTOTP(admin.OTPSecret, body.OTP) || s.useRecoveryCode(body.OTP)
	}
	if !ok {
		s.mu.Lock()
		s.loginFails[key] = append(s.loginFails[key], nowMs())
		s.mu.Unlock()
		s.store.mu.Lock()
		s.store.auditLocked(body.Username, "admin_login", "fail")
		_ = s.store.SaveLocked()
		s.store.mu.Unlock()
		writeErr(w, 401, "AUTH_INVALID")
		return
	}
	s.mu.Lock()
	delete(s.loginFails, key)
	s.mu.Unlock()
	s.store.mu.Lock()
	s.store.auditLocked(body.Username, "admin_login", "ok")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.setAdminCookie(w)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) useRecoveryCode(code string) bool {
	if code == "" {
		return false
	}
	h := hashToken(strings.TrimSpace(code))
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	admin := s.store.DB.Admin
	if admin == nil {
		return false
	}
	for i, rh := range admin.RecoveryHash {
		if rh == h {
			admin.RecoveryHash = append(admin.RecoveryHash[:i], admin.RecoveryHash[i+1:]...)
			_ = s.store.SaveLocked()
			return true
		}
	}
	return false
}

func (s *Server) adminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminIPAllowed(r) {
			writeErr(w, 403, "FORBIDDEN")
			return
		}
		cookie, err := r.Cookie("connect_admin")
		if err != nil {
			writeErr(w, 401, "AUTH_INVALID")
			return
		}
		s.mu.Lock()
		sess := s.adminSess[hashToken(cookie.Value)]
		if sess == nil || nowMs()-sess.lastMs > 30*60*1000 {
			if sess != nil {
				delete(s.adminSess, hashToken(cookie.Value))
			}
			s.mu.Unlock()
			writeErr(w, 401, "AUTH_EXPIRED")
			return
		}
		sess.lastMs = nowMs()
		s.mu.Unlock()
		next(w, r)
	}
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("connect_admin"); err == nil {
		s.mu.Lock()
		delete(s.adminSess, hashToken(cookie.Value))
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "connect_admin", Value: "", Path: "/admin", MaxAge: -1})
	w.WriteHeader(204)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	users, devices := s.hub.onlineCount()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	s.store.mu.Lock()
	db := s.store.DB
	out := map[string]interface{}{
		"version": Version, "uptimeSec": int(time.Since(s.start).Seconds()),
		"memoryMB": mem.Alloc / 1024 / 1024, "goroutines": runtime.NumGoroutine(),
		"onlineUsers": users, "onlineDevices": devices,
		"registeredDevices": len(db.Devices), "accounts": len(db.Accounts),
		"musicUrl": db.Instance.MusicURL, "setupDone": db.Instance.SetupDone,
		"dbDriver": s.cfg.DBDriver, "dbOk": true, "settings": db.Settings,
		"sourceUrl": db.Settings.SourceURL,
	}
	s.store.mu.Unlock()
	writeJSON(w, 200, out)
}

func (s *Server) handleAdminDevices(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	var devs []*Device
	names := map[string]string{}
	for _, a := range s.store.DB.Accounts {
		names[a.ID] = a.CanonicalName
	}
	for _, d := range s.store.DB.Devices {
		devs = append(devs, d)
	}
	s.store.mu.Unlock()
	out := []map[string]interface{}{}
	for _, d := range devs {
		j := s.deviceJSON(d.AccountID, d)
		j["accountId"] = d.AccountID
		j["username"] = names[d.AccountID]
		out = append(out, j)
	}
	writeJSON(w, 200, map[string]interface{}{"devices": out})
}

func (s *Server) handleAdminDisconnect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID string `json:"accountId"`
		DeviceID  string `json:"deviceId"`
	}
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	s.revokeSessionsLocked(body.AccountID, body.DeviceID, "")
	s.store.auditLocked("admin", "force_disconnect", body.DeviceID)
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	s.hub.disconnect(body.AccountID, body.DeviceID, 4403)
	w.WriteHeader(204)
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	var body Settings
	if !decodeJSON(r, &body) {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	cur := s.store.DB.Settings
	if body.DeviceLimit >= 0 {
		cur.DeviceLimit = body.DeviceLimit
	}
	if body.InactiveDays > 0 {
		cur.InactiveDays = body.InactiveDays
	}
	cur.AdminAllowIPs = body.AdminAllowIPs
	cur.TVPairing = body.TVPairing
	cur.BackupEnabled = body.BackupEnabled
	if body.BackupHour >= 0 && body.BackupHour < 24 {
		cur.BackupHour = body.BackupHour
	}
	if body.BackupKeepDays > 0 {
		cur.BackupKeepDays = body.BackupKeepDays
	}
	cur.WebhookURL = body.WebhookURL
	if body.SourceURL != "" {
		cur.SourceURL = body.SourceURL
	}
	s.store.DB.Settings = cur
	s.store.auditLocked("admin", "settings", "ok")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	writeJSON(w, 200, cur)
}

func (s *Server) handleAdminMusic(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MusicURL      string `json:"musicUrl"`
		MusicInternal string `json:"musicInternal"`
	}
	if !decodeJSON(r, &body) || body.MusicURL == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	internal := strings.TrimRight(body.MusicInternal, "/")
	if internal == "" {
		internal = strings.TrimRight(body.MusicURL, "/")
	}
	if err := s.testNavidrome(internal); err != nil {
		writeJSON(w, 503, map[string]string{"code": "MUSIC_UNAVAILABLE", "message": err.Error()})
		return
	}
	s.store.mu.Lock()
	s.store.DB.Instance.MusicURL = strings.TrimRight(body.MusicURL, "/")
	s.store.DB.Instance.MusicInternal = internal
	s.store.auditLocked("admin", "music_url", "ok")
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminMusicTest(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	internal := s.store.DB.Instance.MusicInternal
	s.store.mu.Unlock()
	if err := s.testNavidrome(internal); err != nil {
		writeJSON(w, 503, map[string]string{"code": "MUSIC_UNAVAILABLE", "message": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Current string `json:"current"`
		Next    string `json:"next"`
	}
	if !decodeJSON(r, &body) || len(body.Next) < 15 {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	admin := s.store.DB.Admin
	if admin == nil || !verifyPassword(body.Current, admin.PasswordHash) {
		writeErr(w, 401, "AUTH_INVALID")
		return
	}
	admin.PasswordHash = hashPassword(body.Next)
	s.store.auditLocked(admin.Username, "password_change", "ok")
	_ = s.store.SaveLocked()
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminOTPEnable(w http.ResponseWriter, r *http.Request) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(randBytes(20))
	codes := make([]string, 10)
	hashes := make([]string, 10)
	for i := range codes {
		codes[i] = fmt.Sprintf("%04d-%04d", int(randBytes(2)[0])*256+int(randBytes(1)[0]), int(randBytes(2)[0])*256)
		codes[i] = codes[i][:9]
		hashes[i] = hashToken(codes[i])
	}
	s.store.mu.Lock()
	admin := s.store.DB.Admin
	admin.OTPSecret = secret
	admin.OTPEnabled = true
	admin.RecoveryHash = hashes
	s.store.auditLocked(admin.Username, "otp_enable", "ok")
	_ = s.store.SaveLocked()
	username := admin.Username
	s.store.mu.Unlock()
	writeJSON(w, 200, map[string]interface{}{
		"secret": secret, "recoveryCodes": codes,
		"otpauthUrl": fmt.Sprintf("otpauth://totp/cwMusicConnect:%s?secret=%s&issuer=cwMusicConnect", username, secret),
	})
}

func (s *Server) handleAdminOTPDisable(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	if admin := s.store.DB.Admin; admin != nil {
		admin.OTPEnabled = false
		admin.OTPSecret = ""
		admin.RecoveryHash = nil
		s.store.auditLocked(admin.Username, "otp_disable", "ok")
	}
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	w.WriteHeader(204)
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	logs := append([]string{}, s.logs...)
	s.mu.Unlock()
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", "attachment; filename=connect.log")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, strings.Join(logs, "\n"))
}

func (s *Server) handleAdminBackup(w http.ResponseWriter, r *http.Request) {
	path, err := s.makeBackup()
	if err != nil {
		writeErr(w, 500, "CONNECT_UNAVAILABLE")
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(path))
	http.ServeFile(w, r, path)
}

func (s *Server) handleAdminRestore(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("confirm") != "1" {
		writeJSON(w, 400, map[string]string{"code": "INVALID_PAYLOAD",
			"message": "복원은 현재 데이터를 덮어써요. confirm=1 로 확인해주세요"})
		return
	}
	var reader io.Reader = r.Body
	if strings.Contains(r.Header.Get("Content-Type"), "gzip") || r.URL.Query().Get("gzip") == "1" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			writeErr(w, 400, "INVALID_PAYLOAD")
			return
		}
		defer gz.Close()
		reader = gz
	}
	data, err := io.ReadAll(io.LimitReader(reader, 64<<20))
	if err != nil {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	var db DB
	if err := json.Unmarshal(data, &db); err != nil {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	// 복원한 백업의 세션은 폐기한다(명세 8.6).
	for _, ses := range db.Sessions {
		if ses.RevokedMs == 0 {
			ses.RevokedMs = nowMs()
		}
	}
	s.store.mu.Lock()
	s.store.DB = &db
	s.store.auditLocked("admin", "restore", "ok")
	err = s.store.SaveLocked()
	s.store.mu.Unlock()
	if err != nil {
		writeErr(w, 500, "CONNECT_UNAVAILABLE")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "restored"})
}

func (s *Server) handleAdminUpdate(w http.ResponseWriter, r *http.Request) {
	// 수동 업데이트만: 최신 릴리스를 알리기만 하고 설치하지 않는다(명세 7.15).
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get("https://api.github.com/repos/ImWanderMaker/cwMusic-Connect/releases/latest")
	if err != nil {
		writeJSON(w, 200, map[string]interface{}{"current": Version, "latest": nil,
			"message": "새 버전 확인 실패. 수동 업데이트 가이드를 참고하세요"})
		return
	}
	defer resp.Body.Close()
	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Body    string `json:"body"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel)
	writeJSON(w, 200, map[string]interface{}{
		"current": Version, "latest": rel.TagName, "url": rel.HTMLURL,
		"notes": rel.Body, "message": "자동 설치는 하지 않아요. 백업 후 수동 교체하세요",
	})
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	audit := append([]Audit{}, s.store.DB.Audit...)
	s.store.mu.Unlock()
	writeJSON(w, 200, map[string]interface{}{"audit": audit})
}

func (s *Server) handleAdminAccountReset(w http.ResponseWriter, r *http.Request) {
	// 계정 재생성 초기화(명세 8.1): 해당 이름의 세션과 매핑을 지운다.
	var body struct {
		CanonicalName string `json:"canonicalName"`
	}
	if !decodeJSON(r, &body) || body.CanonicalName == "" {
		writeErr(w, 400, "INVALID_PAYLOAD")
		return
	}
	s.store.mu.Lock()
	for id, acc := range s.store.DB.Accounts {
		if acc.CanonicalName == body.CanonicalName {
			s.revokeSessionsLocked(id, "", "")
			delete(s.store.DB.Accounts, id)
		}
	}
	s.store.auditLocked("admin", "account_reset", body.CanonicalName)
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()
	w.WriteHeader(204)
}
