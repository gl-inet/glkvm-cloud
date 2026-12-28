package http

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"rttys/internal/pkg/password"
	"rttys/xconfig"
)

func TestSecurity_LoginCookie_CSRF_And_RevocationHooks(t *testing.T) {
	cfg := &xconfig.Config{AuthSessionTTL: time.Hour}
	xconfig.InitGlobal(cfg)

	var revokedLogins []string
	var revokedUsers []int64
	var reconciledUsers []int64
	var reconciledAll int

	f := newAPI(t, cfg, func(d *Deps) {
		d.RevokeLoginSession = func(sid string) { revokedLogins = append(revokedLogins, sid) }
		d.RevokeUserSessions = func(uid int64) { revokedUsers = append(revokedUsers, uid) }
		d.ReconcileUserSessions = func(uid int64) { reconciledUsers = append(reconciledUsers, uid) }
		d.ReconcileAllSessions = func() { reconciledAll++ }
	})

	h, err := password.HashPassword("AdminPass123!")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Gorm().Exec(`UPDATE users SET password_hash = ? WHERE id = 1`, h).Error; err != nil {
		t.Fatal(err)
	}

	// 1) POST /api/login sets HttpOnly SameSite=Lax Secure cookie AND returns token
	req := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"admin","password":"AdminPass123!"}`))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = &tls.ConnectionState{}
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)

	var loginEnv struct {
		Code string `json:"code"`
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &loginEnv)
	if loginEnv.Code != "OK" || loginEnv.Data.Token == "" {
		t.Fatalf("login failed: %s", w.Body.String())
	}
	var sidCk *http.Cookie
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "sid" {
			sidCk = ck
		}
	}
	if sidCk == nil || sidCk.Value != loginEnv.Data.Token || !sidCk.HttpOnly || !sidCk.Secure || sidCk.SameSite != http.SameSiteLaxMode {
		t.Fatalf("sid cookie = %+v, want HttpOnly Secure SameSite=Lax", sidCk)
	}

	// 2) CSRF: cross-origin / text/plain POST /api/users rejected
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewBufferString(`{"username":"bad","password":"Password1!","role":"admin"}`))
	csrfReq.Host = "106.55.158.199"
	csrfReq.TLS = &tls.ConnectionState{}
	csrfReq.Header.Set("Content-Type", "text/plain")
	csrfReq.Header.Set("Origin", "https://external.example")
	csrfReq.AddCookie(sidCk)
	wCsrf := httptest.NewRecorder()
	f.r.ServeHTTP(wCsrf, csrfReq)
	if wCsrf.Code != http.StatusForbidden {
		t.Fatalf("CSRF POST /api/users status = %d, want 403", wCsrf.Code)
	}

	// 3) Valid same-origin JSON POST /api/users creates bob
	okReq := httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewBufferString(`{"username":"bob","password":"Password1!","repassword":"Password1!","role":"admin"}`))
	okReq.Host = "106.55.158.199"
	okReq.TLS = &tls.ConnectionState{}
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("Origin", "https://106.55.158.199")
	okReq.AddCookie(sidCk)
	wOk := httptest.NewRecorder()
	f.r.ServeHTTP(wOk, okReq)
	if wOk.Code != http.StatusOK {
		t.Fatalf("valid POST /api/users status = %d body=%s", wOk.Code, wOk.Body.String())
	}

	// Login as bob
	bLogin := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"bob","password":"Password1!"}`))
	bLogin.Header.Set("Content-Type", "application/json")
	wb := httptest.NewRecorder()
	f.r.ServeHTTP(wb, bLogin)
	var bEnv struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wb.Body.Bytes(), &bEnv)

	var bobID int64
	f.db.Gorm().Raw(`SELECT id FROM users WHERE username = 'bob'`).Scan(&bobID)

	// 4) Admin changes bob's password -> invalidates bob's login session AND calls RevokeUserSessions(bobID)
	upd := httptest.NewRequest(http.MethodPut, "/api/users/"+strconv.FormatInt(bobID, 10), bytes.NewBufferString(`{"password":"NewPassword2!","repassword":"NewPassword2!"}`))
	upd.Host = "106.55.158.199"
	upd.TLS = &tls.ConnectionState{}
	upd.Header.Set("Content-Type", "application/json")
	upd.Header.Set("Origin", "https://106.55.158.199")
	upd.AddCookie(sidCk)
	wUpd := httptest.NewRecorder()
	f.r.ServeHTTP(wUpd, upd)
	if wUpd.Code != http.StatusOK {
		t.Fatalf("update password status=%d body=%s", wUpd.Code, wUpd.Body.String())
	}
	if len(revokedUsers) != 1 || revokedUsers[0] != bobID {
		t.Errorf("revokedUsers = %v, want [%d]", revokedUsers, bobID)
	}
	meReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	meReq.AddCookie(&http.Cookie{Name: "sid", Value: bEnv.Data.Token})
	wMe := httptest.NewRecorder()
	f.r.ServeHTTP(wMe, meReq)
	var meEnv struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(wMe.Body.Bytes(), &meEnv)
	if meEnv.Code != "AUTH_EXPIRED" {
		t.Errorf("bob old sid after password change: code=%s, want AUTH_EXPIRED", meEnv.Code)
	}

	// 5) Logout invokes RevokeLoginSession
	loReq := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	loReq.Host = "106.55.158.199"
	loReq.TLS = &tls.ConnectionState{}
	loReq.Header.Set("Origin", "https://106.55.158.199")
	loReq.AddCookie(sidCk)
	wLo := httptest.NewRecorder()
	f.r.ServeHTTP(wLo, loReq)
	if len(revokedLogins) != 1 || revokedLogins[0] != loginEnv.Data.Token {
		t.Errorf("revokedLogins = %v, want [%s]", revokedLogins, loginEnv.Data.Token)
	}

	// 6) SetUserGroups calls ReconcileUserSessions
	env := f.call(t, http.MethodPut, "/api/users/2/user-groups", "sid-admin", map[string]any{"groupIds": []int64{}})
	if env.Code != "OK" || len(reconciledUsers) != 1 || reconciledUsers[0] != 2 {
		t.Errorf("SetUserGroups: code=%s reconciledUsers=%v", env.Code, reconciledUsers)
	}

	// 7) DeleteUser calls RevokeUserSessions
	env = f.call(t, http.MethodDelete, "/api/users/"+strconv.FormatInt(bobID, 10), "sid-admin", nil)
	if env.Code != "OK" || len(revokedUsers) != 2 || revokedUsers[1] != bobID {
		t.Errorf("DeleteUser: code=%s revokedUsers=%v", env.Code, revokedUsers)
	}
	_ = reconciledAll
}

func TestSecurity_LoginCSRF_And_DeviceGroupReconcile(t *testing.T) {
	cfg := &xconfig.Config{AuthSessionTTL: time.Hour}
	xconfig.InitGlobal(cfg)

	reconcileCalls := 0
	f := newAPI(t, cfg, func(d *Deps) {
		d.ReconcileAllSessions = func() { reconcileCalls++ }
	})
	h, _ := password.HashPassword("AdminPass123!")
	f.db.Gorm().Exec(`UPDATE users SET password_hash = ? WHERE id = 1`, h)
	f.db.Gorm().Exec(`INSERT INTO device_groups(id, name) VALUES (11, 'dgA'), (12, 'dgB')`)
	f.db.Gorm().Exec(`INSERT INTO devices(id, ddns, mac, device_group_id) VALUES (31, 'dev31', 'aa:31', 11)`)

	// L1: cross-site and cross-port text/plain login CSRF blocked, no sid cookie set
	for name, hdr := range map[string][3]string{
		"cross-site text/plain": {"text/plain", "https://other.example", "cross-site"},
		"same-site :10443":      {"text/plain", "https://106.55.158.199:10443", "same-site"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewBufferString(`{"username":"admin","password":"AdminPass123!"}`))
		req.Host = "106.55.158.199"
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Content-Type", hdr[0])
		req.Header.Set("Origin", hdr[1])
		req.Header.Set("Sec-Fetch-Site", hdr[2])
		w := httptest.NewRecorder()
		f.r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: status=%d cookies=%v, want 403 and no cookie", name, w.Code, w.Result().Cookies())
		}
	}

	// M1: AddDevices and CreateDeviceGroup(with deviceIds) both trigger ReconcileAllSessions
	reconcileCalls = 0
	if env := f.call(t, http.MethodPost, "/api/device-groups/12/devices", "sid-admin", map[string]any{"deviceIds": []int64{31}}); env.Code != "OK" || reconcileCalls == 0 {
		t.Errorf("AddDevices: code=%s reconcileCalls=%d", env.Code, reconcileCalls)
	}
	reconcileCalls = 0
	if env := f.call(t, http.MethodPost, "/api/device-groups", "sid-admin", map[string]any{"name": "dgNew", "deviceIds": []int64{31}}); env.Code != "OK" || reconcileCalls == 0 {
		t.Errorf("CreateDeviceGroup with devices: code=%s reconcileCalls=%d", env.Code, reconcileCalls)
	}
}
