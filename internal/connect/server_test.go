// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeNavidrome(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if strings.HasSuffix(r.URL.Path, "/ping.view") {
			fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":40,"message":"auth"}}}`)
			return
		}
		u, salt, token := r.Form.Get("u"), r.Form.Get("s"), r.Form.Get("t")
		sum := md5.Sum([]byte("password123456" + salt))
		if hex.EncodeToString(sum[:]) != token {
			fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":40}}}`)
			return
		}
		fmt.Fprintf(w, `{"subsonic-response":{"status":"ok","user":{"username":%q}}}`, u)
	}))
}

func testServer(t *testing.T) (*Server, string) {
	t.Helper()
	nav := fakeNavidrome(t)
	t.Cleanup(nav.Close)
	cfg := Config{Addr: ":0", DataDir: t.TempDir(), DBDriver: "json",
		MusicURL: nav.URL, MusicInternal: nav.URL,
		AdminUser: "admin", AdminPassword: "admin-password-15"}
	cfg.BackupDir = cfg.DataDir + "/backups"
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return srv, nav.URL
}

func doJSON(t *testing.T, h http.Handler, method, path, token, body string) (int, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestAuthAndDevices(t *testing.T) {
	srv, _ := testServer(t)
	h := srv.Handler()
	dev := newUUID()
	code, ch := doJSON(t, h, "POST", "/v1/auth/challenges", "",
		fmt.Sprintf(`{"username":"alice","deviceId":%q}`, dev))
	if code != 201 {
		t.Fatalf("challenge %d %v", code, ch)
	}
	salt := ch["salt"].(string)
	sum := md5.Sum([]byte("password123456" + salt))
	code, ses := doJSON(t, h, "POST", "/v1/auth/sessions", "",
		fmt.Sprintf(`{"challengeId":%q,"deviceId":%q,"t":%q}`, ch["challengeId"], dev, hex.EncodeToString(sum[:])))
	if code != 201 {
		t.Fatalf("session %d %v", code, ses)
	}
	token := ses["accessToken"].(string)
	code, _ = doJSON(t, h, "PUT", "/v1/devices/"+dev, token,
		`{"name":"폰","model":"POCO","platform":"android","appVersion":"0.1.0"}`)
	if code != 200 {
		t.Fatalf("put device %d", code)
	}
	code, list := doJSON(t, h, "GET", "/v1/devices", token, "")
	if code != 200 || len(list["devices"].([]interface{})) != 1 {
		t.Fatalf("list %d %v", code, list)
	}
	// 설정: 공유 키는 적용되고, 기기 로컬 키는 충돌로 거부된다.
	code, res := doJSON(t, h, "PATCH", "/v1/settings", token,
		`{"baseRev":0,"changes":[{"key":"theme","value":"dark","changedAtMs":1000,"counter":1},{"key":"volume","value":50,"changedAtMs":1000,"counter":2}]}`)
	if code != 200 || len(res["applied"].([]interface{})) != 1 {
		t.Fatalf("settings %d %v", code, res)
	}
	// 갱신 토큰 회전과 재사용 시 계열 폐기.
	refresh := ses["refreshToken"].(string)
	code, ses2 := doJSON(t, h, "POST", "/v1/auth/refresh", "",
		fmt.Sprintf(`{"refreshToken":%q,"deviceId":%q}`, refresh, dev))
	if code != 200 {
		t.Fatalf("refresh %d %v", code, ses2)
	}
	code, _ = doJSON(t, h, "POST", "/v1/auth/refresh", "",
		fmt.Sprintf(`{"refreshToken":%q,"deviceId":%q}`, refresh, dev))
	if code != 401 {
		t.Fatalf("reuse should be 401, got %d", code)
	}
}

func TestInfoAndHealth(t *testing.T) {
	srv, _ := testServer(t)
	h := srv.Handler()
	code, info := doJSON(t, h, "GET", "/v1/info", "", "")
	if code != 200 || info["instanceId"] == "" {
		t.Fatalf("info %d %v", code, info)
	}
	code, _ = doJSON(t, h, "GET", "/health/ready", "", "")
	if code != 200 {
		t.Fatalf("ready %d", code)
	}
}
