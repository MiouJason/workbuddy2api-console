package panel

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// RFC 6070 / OpenSSL PBKDF2-HMAC-SHA256 known-answer vectors.
func TestPBKDF2SHA256Vectors(t *testing.T) {
	cases := []struct {
		password string
		salt     string
		iter     int
		dkLen    int
		wantHex  string
	}{
		{
			password: "password",
			salt:     "salt",
			iter:     1,
			dkLen:    32,
			wantHex:  "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b",
		},
		{
			password: "password",
			salt:     "salt",
			iter:     2,
			dkLen:    32,
			wantHex:  "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43",
		},
		{
			password: "password",
			salt:     "salt",
			iter:     4096,
			dkLen:    32,
			wantHex:  "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a",
		},
		{
			password: "passwordPASSWORDpassword",
			salt:     "saltSALTsaltSALTsaltSALTsaltSALTsalt",
			iter:     4096,
			dkLen:    40,
			wantHex:  "348c89dbcbd32b2f32d814b8116e84cf2b17347ebc1800181c4e2a1fb8dd53e1c635518c7dac47e9",
		},
	}

	for _, tc := range cases {
		got := hex.EncodeToString(pbkdf2SHA256([]byte(tc.password), []byte(tc.salt), tc.iter, tc.dkLen))
		if got != tc.wantHex {
			t.Fatalf("pbkdf2SHA256(%q, %q, %d) = %s, want %s", tc.password, tc.salt, tc.iter, got, tc.wantHex)
		}
	}
}

func TestVerifyExistingPythonSettingsJSON(t *testing.T) {
	dir := t.TempDir()
	saltHex := "00112233445566778899aabbccddeeff"
	saltBytes, _ := hex.DecodeString(saltHex)
	hashHex := hex.EncodeToString(pbkdf2SHA256([]byte("s3cr3t-pass!"), saltBytes, DefaultPBKDF2Rounds, 32))

	settings := map[string]any{
		"panel_password_salt":    saltHex,
		"panel_password_rounds":  DefaultPBKDF2Rounds,
		"panel_password_hash":    hashHex,
		"panel_password_default": false,
		"ui_language":            "en",
		"unrelated_int":          9007199254740991,
	}
	raw, _ := json.MarshalIndent(settings, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	auth := NewAuth(dir)
	if auth.PasswordIsDefault() {
		t.Fatalf("expected PasswordIsDefault() == false")
	}
	if !auth.VerifyPassword("s3cr3t-pass!") {
		t.Fatalf("expected valid password to verify")
	}
	if auth.VerifyPassword("admin") || auth.VerifyPassword("wrong") {
		t.Fatalf("expected invalid passwords to be rejected")
	}
}

func TestLoginSessionCookieHeadersLogoutAndPasswordChange(t *testing.T) {
	dir := t.TempDir()
	// Seed settings.json with unrelated keys to verify atomic preservation
	seed := `{"ui_language":"zh-Hant","custom_flag":true,"nested":{"keep":123456789012345}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	auth := NewAuth(dir)

	// 1. /panel/status before login
	req := httptest.NewRequest(http.MethodGet, "/panel/status", nil)
	rec := httptest.NewRecorder()
	auth.HandleStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d", rec.Code)
	}
	var statusResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	if statusResp["authenticated"] != false || statusResp["panel_password_is_default"] != true {
		t.Fatalf("unexpected status before login: %+v", statusResp)
	}

	// 2. /panel/login with default "admin"
	loginReq := httptest.NewRequest(http.MethodPost, "/panel/login", bytes.NewBufferString(`{"password":"admin"}`))
	loginReq.RemoteAddr = "198.51.100.10:5555"
	loginRec := httptest.NewRecorder()
	auth.HandleLogin(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp map[string]any
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	tok, _ := loginResp["token"].(string)
	if tok == "" || loginResp["using_default_password"] != true {
		t.Fatalf("unexpected login resp: %+v", loginResp)
	}

	// Verify HttpOnly cookie set
	cookies := loginRec.Result().Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.Value != tok {
		t.Fatalf("expected HttpOnly %s cookie matching token, got %+v", SessionCookieName, sessCookie)
	}

	// 3. IsPanelOK accepts cookie, X-Panel-Token, and Authorization: Bearer
	rCookie := httptest.NewRequest(http.MethodGet, "/panel/status", nil)
	rCookie.AddCookie(sessCookie)
	if !auth.IsPanelOK(rCookie) {
		t.Fatalf("cookie auth failed")
	}

	rHeader := httptest.NewRequest(http.MethodGet, "/panel/status", nil)
	rHeader.Header.Set("X-Panel-Token", tok)
	if !auth.IsPanelOK(rHeader) {
		t.Fatalf("X-Panel-Token auth failed")
	}

	rBearer := httptest.NewRequest(http.MethodGet, "/panel/status", nil)
	rBearer.Header.Set("Authorization", "Bearer "+tok)
	if !auth.IsPanelOK(rBearer) {
		t.Fatalf("Authorization Bearer panel token auth failed")
	}

	// API key in Authorization header must NOT pass panel auth
	rFakeBearer := httptest.NewRequest(http.MethodGet, "/panel/status", nil)
	rFakeBearer.Header.Set("Authorization", "Bearer sk-not-a-panel-token")
	if auth.IsPanelOK(rFakeBearer) {
		t.Fatalf("non-panel bearer token must not authenticate panel")
	}

	// Create a second browser session before changing password to verify v2.3.9 RevokeOthers:
	// current tab's token stays valid (avoiding 401 kick race) while other sessions are revoked.
	otherTok, err := auth.CreateSessionToken()
	if err != nil {
		t.Fatalf("create other token: %v", err)
	}

	// 4. Change password -> atomically updates settings.json preserving unrelated keys,
	//    revokes other sessions, preserves current session, and issues a new token.
	chgReq := httptest.NewRequest(http.MethodPost, "/panel/password", bytes.NewBufferString(`{"current":"admin","new":"myNewPass99"}`))
	chgReq.Header.Set("X-Panel-Token", tok)
	chgRec := httptest.NewRecorder()
	auth.HandleChangePassword(chgRec, chgReq)
	if chgRec.Code != http.StatusOK {
		t.Fatalf("change password status = %d, body = %s", chgRec.Code, chgRec.Body.String())
	}
	var chgResp map[string]any
	_ = json.Unmarshal(chgRec.Body.Bytes(), &chgResp)
	newTok, _ := chgResp["token"].(string)
	if newTok == "" || chgResp["using_default_password"] != false {
		t.Fatalf("unexpected change password resp: %+v", chgResp)
	}

	// Other browser session must be revoked; current tab's token + new token remain valid.
	if auth.VerifySessionToken(otherTok) {
		t.Fatalf("other browser session should be invalidated after password change")
	}
	if !auth.VerifySessionToken(tok) {
		t.Fatalf("current tab session should remain valid after password change (v2.3.9 RevokeOthers)")
	}
	if !auth.VerifySessionToken(newTok) {
		t.Fatalf("new token should be valid")
	}

	// Verify settings.json preserved unrelated keys + precision
	savedRaw, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(savedRaw), `"123456789012345"`) && !strings.Contains(string(savedRaw), `123456789012345`) {
		t.Fatalf("unrelated large int lost: %s", string(savedRaw))
	}
	if !strings.Contains(string(savedRaw), `"ui_language": "zh-Hant"`) || !strings.Contains(string(savedRaw), `"custom_flag": true`) {
		t.Fatalf("unrelated keys lost: %s", string(savedRaw))
	}
	if !auth.VerifyPassword("myNewPass99") || auth.VerifyPassword("admin") {
		t.Fatalf("updated password verification failed")
	}

	// 5. Logout revokes newTok
	loReq := httptest.NewRequest(http.MethodPost, "/panel/logout", nil)
	loReq.Header.Set("X-Panel-Token", newTok)
	loRec := httptest.NewRecorder()
	auth.HandleLogout(loRec, loReq)
	if loRec.Code != http.StatusOK {
		t.Fatalf("logout status = %d", loRec.Code)
	}
	if auth.VerifySessionToken(newTok) {
		t.Fatalf("token should be revoked after logout")
	}
}

func TestLoginRateLimitAndTTL(t *testing.T) {
	dir := t.TempDir()
	auth := NewAuth(dir)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	auth.nowFn = func() time.Time { return now }

	// 5 failures -> 6th returns 429
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/panel/login", bytes.NewBufferString(`{"password":"wrong"}`))
		req.RemoteAddr = "203.0.113.5:1234"
		rec := httptest.NewRecorder()
		auth.HandleLogin(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, rec.Code)
		}
	}

	req6 := httptest.NewRequest(http.MethodPost, "/panel/login", bytes.NewBufferString(`{"password":"admin"}`))
	req6.RemoteAddr = "203.0.113.5:1234"
	rec6 := httptest.NewRecorder()
	auth.HandleLogin(rec6, req6)
	if rec6.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 6: got %d, want 429", rec6.Code)
	}

	// Different IP is unaffected
	otherReq := httptest.NewRequest(http.MethodPost, "/panel/login", bytes.NewBufferString(`{"password":"admin"}`))
	otherReq.RemoteAddr = "203.0.113.6:1234"
	otherRec := httptest.NewRecorder()
	auth.HandleLogin(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Fatalf("other IP got %d, want 200", otherRec.Code)
	}
	var otherResp map[string]any
	_ = json.Unmarshal(otherRec.Body.Bytes(), &otherResp)
	tok := otherResp["token"].(string)

	// Token valid for 7 days, expired after 7 days + 1s
	now = now.Add(7*24*time.Hour - time.Second)
	if !auth.VerifySessionToken(tok) {
		t.Fatalf("token should still be valid just before 7d TTL")
	}
	now = now.Add(2 * time.Second)
	if auth.VerifySessionToken(tok) {
		t.Fatalf("token should be expired after 7d TTL")
	}

	// Rate limit window expires after 60s
	reqAfter := httptest.NewRequest(http.MethodPost, "/panel/login", bytes.NewBufferString(`{"password":"admin"}`))
	reqAfter.RemoteAddr = "203.0.113.5:1234"
	recAfter := httptest.NewRecorder()
	auth.HandleLogin(recAfter, reqAfter)
	if recAfter.Code != http.StatusOK {
		t.Fatalf("login after rate window got %d, want 200", recAfter.Code)
	}
}

func TestServeDashboardHotReloadLangAndETag304(t *testing.T) {
	dir := t.TempDir()
	dashPath := filepath.Join(dir, "dashboard.html")
	initial := `<!doctype html><html data-ui-language="__WB_UI_LANGUAGE__"><body>v1</body></html>`
	if err := os.WriteFile(dashPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	lang := "zh"
	handler := ServeDashboard(dashPath, func() string { return lang })

	// 1. Initial 200 with zh
	rec1 := httptest.NewRecorder()
	handler(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("initial status = %d", rec1.Code)
	}
	if !strings.Contains(rec1.Body.String(), `data-ui-language="zh"`) {
		t.Fatalf("language not substituted: %s", rec1.Body.String())
	}
	etag1 := rec1.Header().Get("ETag")
	if etag1 == "" || !strings.HasPrefix(etag1, `"`) {
		t.Fatalf("expected strong ETag, got %q", etag1)
	}

	// 2. Matching If-None-Match -> 304 with empty body
	req304 := httptest.NewRequest(http.MethodGet, "/", nil)
	req304.Header.Set("If-None-Match", etag1)
	rec304 := httptest.NewRecorder()
	handler(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 must have empty body, got %d bytes", rec304.Body.Len())
	}

	// Weak ETag variant also matches per RFC 7232 §3.2
	reqWeak := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWeak.Header.Set("If-None-Match", "W/"+etag1)
	recWeak := httptest.NewRecorder()
	handler(recWeak, reqWeak)
	if recWeak.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for weak ETag match, got %d", recWeak.Code)
	}

	// 3. Language changes -> ETag changes -> 200 even with old If-None-Match
	lang = "en"
	reqEn := httptest.NewRequest(http.MethodGet, "/", nil)
	reqEn.Header.Set("If-None-Match", etag1)
	recEn := httptest.NewRecorder()
	handler(recEn, reqEn)
	if recEn.Code != http.StatusOK {
		t.Fatalf("expected 200 after lang change, got %d", recEn.Code)
	}
	if !strings.Contains(recEn.Body.String(), `data-ui-language="en"`) {
		t.Fatalf("en language not substituted: %s", recEn.Body.String())
	}
	etagEn := recEn.Header().Get("ETag")
	if etagEn == etag1 {
		t.Fatalf("ETag did not change when language changed")
	}

	// 4. Hot-reload on disk update -> new ETag + new body
	updated := `<!doctype html><html data-ui-language="__WB_UI_LANGUAGE__"><body>v2-hot-reloaded</body></html>`
	if err := os.WriteFile(dashPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	reqHot := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHot.Header.Set("If-None-Match", etagEn)
	recHot := httptest.NewRecorder()
	handler(recHot, reqHot)
	if recHot.Code != http.StatusOK {
		t.Fatalf("expected 200 after file edit, got %d", recHot.Code)
	}
	if !strings.Contains(recHot.Body.String(), "v2-hot-reloaded") {
		t.Fatalf("hot-reload failed: %s", recHot.Body.String())
	}
}
