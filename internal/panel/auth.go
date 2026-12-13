package panel

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultPanelPassword is the initial password when none has been configured.
	DefaultPanelPassword = "admin"
	// DefaultPBKDF2Rounds matches wb_settings.PBKDF2_ROUNDS.
	DefaultPBKDF2Rounds = 120000
	// SessionCookieName is the HttpOnly cookie carrying the signed panel session token.
	SessionCookieName = "wb_panel_session"
	// SessionTTL is the 7-day lifetime of a panel session token.
	SessionTTL = 7 * 24 * time.Hour

	pbkdf2KeyLen      = 32
	saltBytesLen      = 16
	loginRateWindow   = 60 * time.Second
	loginRateMaxFails = 5
	maxAuthBodyBytes  = 64 * 1024
	tokenVersion      = "v1"
)

// pbkdf2SHA256 implements RFC 2898 / RFC 8018 PBKDF2-HMAC-SHA256 using only Go stdlib.
func pbkdf2SHA256(password, salt []byte, iterations, keyLen int) []byte {
	if iterations <= 0 || keyLen <= 0 {
		return nil
	}
	const hashLen = sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)

	var blockBuf [4]byte
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)

	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))

		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write(blockBuf[:])
		u = mac.Sum(u[:0])
		copy(t, u)

		for i := 2; i <= iterations; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := 0; j < hashLen; j++ {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// Auth manages web panel password verification, signed HMAC-SHA256 sessions,
// per-IP login rate limiting, and atomic password updates in accounts/settings.json.
type Auth struct {
	accountsDir string
	signingKey  []byte
	ttl         time.Duration
	nowFn       func() time.Time

	fileMu sync.Mutex

	mu         sync.Mutex
	generation uint64
	revoked    map[string]time.Time
	keptTokens map[string]time.Time // tokens exempted from previous generation bump (v2.3.9 RevokeOthers) // token -> expiresAt

	rateMu        sync.Mutex
	loginAttempts map[string][]time.Time
}

// NewAuth creates a panel Auth controller backed by accountsDir/settings.json.
func NewAuth(accountsDir string) *Auth {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// crypto/rand failure is effectively impossible on modern OSes; fall back
		// to time-derived entropy rather than panicking inside a constructor.
		h := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", time.Now().UnixNano(), accountsDir)))
		copy(key, h[:])
	}
	return &Auth{
		accountsDir:   accountsDir,
		signingKey:    key,
		ttl:           SessionTTL,
		nowFn:         time.Now,
		generation:    1,
		revoked:       make(map[string]time.Time),
		keptTokens:    make(map[string]time.Time),
		loginAttempts: make(map[string][]time.Time),
	}
}

func (a *Auth) settingsPath() string {
	return filepath.Join(a.accountsDir, "settings.json")
}

func (a *Auth) readSettingsMap() (map[string]any, error) {
	raw, err := os.ReadFile(a.settingsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("settings.json top-level value must be a JSON object")
	}
	return m, nil
}

func (a *Auth) writeSettingsMapAtomic(m map[string]any) error {
	if err := os.MkdirAll(a.accountsDir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(a.accountsDir, "settings.json.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if prev, rerr := os.ReadFile(a.settingsPath()); rerr == nil && len(bytes.TrimSpace(prev)) > 0 {
		_ = os.WriteFile(a.settingsPath()+".bak", prev, 0o600)
	}
	if err := os.Rename(tmpName, a.settingsPath()); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asInt(v any) int {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

// PasswordIsDefault reports whether the panel is currently using the default "admin" password.
// SettingsParseError returns a non-empty message if settings.json is corrupt.
func (a *Auth) SettingsParseError() string {
	if _, err := a.readSettingsMap(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *Auth) PasswordIsDefault() bool {
	data, err := a.readSettingsMap()
	if err != nil {
		// v2.3.10 (#62): never fall back to default "admin" password on corrupt settings.json.
		return false
	}
	if strings.TrimSpace(asString(data["panel_password_hash"])) == "" {
		return true
	}
	return asBool(data["panel_password_default"])
}

// VerifyPassword checks password against accounts/settings.json (PBKDF2-HMAC-SHA256)
// or falls back to DefaultPanelPassword ("admin") when unset/default.
func (a *Auth) VerifyPassword(password string) bool {
	data, err := a.readSettingsMap()
	if err != nil {
		return false
	}
	stored := strings.TrimSpace(asString(data["panel_password_hash"]))
	if stored == "" || asBool(data["panel_password_default"]) {
		return subtle.ConstantTimeCompare([]byte(password), []byte(DefaultPanelPassword)) == 1
	}
	saltHex := strings.TrimSpace(asString(data["panel_password_salt"]))
	if saltHex == "" {
		return false
	}
	saltBytes, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	rounds := asInt(data["panel_password_rounds"])
	if rounds <= 0 {
		rounds = DefaultPBKDF2Rounds
	}
	derived := hex.EncodeToString(pbkdf2SHA256([]byte(password), saltBytes, rounds, pbkdf2KeyLen))
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(derived)), []byte(strings.ToLower(stored))) == 1
}

// SetPassword atomically updates the panel password fields in accounts/settings.json
// while preserving all unrelated keys.
func (a *Auth) SetPassword(password string) error {
	a.fileMu.Lock()
	defer a.fileMu.Unlock()

	data, err := a.readSettingsMap()
	if err != nil {
		return err
	}
	if password == DefaultPanelPassword {
		delete(data, "panel_password_salt")
		delete(data, "panel_password_rounds")
		data["panel_password_hash"] = ""
		data["panel_password_default"] = true
	} else {
		salt := make([]byte, saltBytesLen)
		if _, err := rand.Read(salt); err != nil {
			return fmt.Errorf("generate salt: %w", err)
		}
		saltHex := hex.EncodeToString(salt)
		hashHex := hex.EncodeToString(pbkdf2SHA256([]byte(password), salt, DefaultPBKDF2Rounds, pbkdf2KeyLen))
		data["panel_password_salt"] = saltHex
		data["panel_password_rounds"] = DefaultPBKDF2Rounds
		data["panel_password_hash"] = hashHex
		data["panel_password_default"] = false
	}
	return a.writeSettingsMapAtomic(data)
}

func (a *Auth) apiKeyConfigured() bool {
	data, err := a.readSettingsMap()
	if err != nil {
		return false
	}
	if list, ok := data["api_keys"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if asString(m["deleted_at"]) != "" {
				continue
			}
			if strings.TrimSpace(asString(m["key"])) != "" {
				return true
			}
		}
	}
	if asBool(data["api_key_set"]) && strings.TrimSpace(asString(data["api_key"])) != "" {
		return true
	}
	return false
}

// CreateSessionToken mints a signed HMAC-SHA256 token valid for 7 days.
func (a *Auth) CreateSessionToken() (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	now := a.nowFn()
	exp := now.Add(a.ttl)

	a.mu.Lock()
	gen := a.generation
	for k, v := range a.revoked {
		if now.After(v) {
			delete(a.revoked, k)
		}
	}
	a.mu.Unlock()

	payload := fmt.Sprintf("%s:%d:%d:%d:%s", tokenVersion, now.Unix(), exp.Unix(), gen, hex.EncodeToString(nonce))
	payloadB64 := base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig := a.sign(payloadB64)
	return payloadB64 + "." + sig, nil
}

func (a *Auth) sign(payloadB64 string) string {
	mac := hmac.New(sha256.New, a.signingKey)
	mac.Write([]byte(payloadB64))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *Auth) parseAndVerifyToken(token string) (expUnix int64, ok bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return 0, false
	}
	dot := strings.IndexByte(token, '.')
	if dot <= 0 || dot == len(token)-1 {
		return 0, false
	}
	payloadB64 := token[:dot]
	sigB64 := token[dot+1:]
	expectedSig := a.sign(payloadB64)
	if !hmac.Equal([]byte(sigB64), []byte(expectedSig)) {
		return 0, false
	}

	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return 0, false
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 5 || parts[0] != tokenVersion {
		return 0, false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return 0, false
	}
	gen, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil {
		return 0, false
	}

	now := a.nowFn()
	if now.Unix() > exp {
		return 0, false
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if _, revoked := a.revoked[token]; revoked {
		return 0, false
	}
	if gen != a.generation {
		if keepExp, kept := a.keptTokens[token]; kept && !now.After(keepExp) {
			return exp, true
		}
		return 0, false
	}
	return exp, true
}

// VerifySessionToken reports whether token is a valid, unexpired, unrevoked session token.
func (a *Auth) VerifySessionToken(token string) bool {
	_, ok := a.parseAndVerifyToken(token)
	return ok
}

// RevokeToken invalidates a single session token.
func (a *Auth) RevokeToken(token string) {
	exp, ok := a.parseAndVerifyToken(token)
	if !ok {
		return
	}
	now := a.nowFn()
	a.mu.Lock()
	for k, v := range a.revoked {
		if now.After(v) {
			delete(a.revoked, k)
		}
	}
	a.revoked[strings.TrimSpace(token)] = time.Unix(exp, 0)
	a.mu.Unlock()
}

// RevokeAll invalidates every previously issued session token by advancing the signing generation.
func (a *Auth) RevokeAll() {
	a.mu.Lock()
	a.generation++
	clear(a.revoked)
	clear(a.keptTokens)
	a.mu.Unlock()
}

// RevokeOthers invalidates all previously issued sessions EXCEPT keepToken (v2.3.9),
// eliminating the race where in-flight background polls from the current browser tab
// hit 401 right after changing the panel password.
func (a *Auth) RevokeOthers(keepToken string) {
	keepToken = strings.TrimSpace(keepToken)
	var keepExp int64
	var keepValid bool
	if keepToken != "" {
		keepExp, keepValid = a.parseAndVerifyToken(keepToken)
	}
	a.mu.Lock()
	a.generation++
	clear(a.revoked)
	clear(a.keptTokens)
	if keepValid && keepExp > 0 {
		a.keptTokens[keepToken] = time.Unix(keepExp, 0)
	}
	a.mu.Unlock()
}

func extractCandidateTokens(r *http.Request) []string {
	if r == nil {
		return nil
	}
	var out []string
	if tok := strings.TrimSpace(r.Header.Get("X-Panel-Token")); tok != "" {
		out = append(out, tok)
	}
	if c, err := r.Cookie(SessionCookieName); err == nil {
		if tok := strings.TrimSpace(c.Value); tok != "" {
			out = append(out, tok)
		}
	}
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			if tok := strings.TrimSpace(authz[7:]); tok != "" {
				out = append(out, tok)
			}
		} else {
			out = append(out, authz)
		}
	}
	return out
}

// IsPanelOK returns true if the request carries a valid signed panel session token
// via X-Panel-Token header, wb_panel_session HttpOnly cookie, or Authorization header.
func (a *Auth) IsPanelOK(r *http.Request) bool {
	for _, tok := range extractCandidateTokens(r) {
		if a.VerifySessionToken(tok) {
			return true
		}
	}
	return false
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r != nil && r.TLS != nil,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r != nil && r.TLS != nil,
	})
}

func parseHeaderIP(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(text); err == nil {
		text = host
	}
	text = strings.Trim(text, "[]")
	ip := net.ParseIP(text)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func peerIsTrustedProxy(peerIP string) bool {
	ip := net.ParseIP(peerIP)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

func loginRateLimitKey(r *http.Request) string {
	peer := "127.0.0.1"
	if r != nil && r.RemoteAddr != "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
			peer = host
		} else {
			peer = r.RemoteAddr
		}
	}
	if parsed := parseHeaderIP(peer); parsed != "" {
		peer = parsed
	}
	if r == nil || !peerIsTrustedProxy(peer) {
		return peer
	}
	if realIP := parseHeaderIP(r.Header.Get("X-Real-IP")); realIP != "" {
		return realIP
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		first := strings.Split(fwd, ",")[0]
		if via := parseHeaderIP(first); via != "" {
			return via
		}
	}
	return peer
}

func (a *Auth) checkRateLimit(clientIP string, now time.Time) (limited bool, waitSec int) {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()

	cutoff := now.Add(-loginRateWindow)
	for ip, times := range a.loginAttempts {
		kept := times[:0]
		for _, ts := range times {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(a.loginAttempts, ip)
		} else {
			a.loginAttempts[ip] = kept
		}
	}

	attempts := a.loginAttempts[clientIP]
	if len(attempts) >= loginRateMaxFails {
		remaining := loginRateWindow - now.Sub(attempts[0])
		sec := int(math.Ceil(remaining.Seconds()))
		if sec < 1 {
			sec = 1
		}
		return true, sec
	}
	return false, 0
}

func (a *Auth) recordLoginFailure(clientIP string, now time.Time) {
	a.rateMu.Lock()
	a.loginAttempts[clientIP] = append(a.loginAttempts[clientIP], now)
	a.rateMu.Unlock()
}

func (a *Auth) clearLoginFailures(clientIP string) {
	a.rateMu.Lock()
	delete(a.loginAttempts, clientIP)
	a.rateMu.Unlock()
}

// HandleStatus serves GET /panel/status without requiring authentication.
func (a *Auth) HandleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"panel_password_required":   true,
		"panel_password_is_default": a.PasswordIsDefault(),
		"authenticated":             a.IsPanelOK(r),
		"crypto_ok":                 true,
		"api_key_set":               a.apiKeyConfigured(),
	})
}

// HandleLogin serves POST /panel/login with per-IP rate limiting (5 failures / 60s),
// PBKDF2-HMAC-SHA256 verification, and signed session token issuance (JSON + HttpOnly cookie).
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	payload, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload", "invalid_request_error")
		return
	}

	clientIP := loginRateLimitKey(r)
	now := a.nowFn()
	if limited, waitSec := a.checkRateLimit(clientIP, now); limited {
		w.Header().Set("Retry-After", strconv.Itoa(waitSec))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many login attempts, please wait %ds", waitSec), "rate_limit_error")
		return
	}

	password := asString(payload["password"])
	if !a.VerifyPassword(password) {
		a.recordLoginFailure(clientIP, now)
		writeError(w, http.StatusUnauthorized, "invalid panel password", "invalid_request_error")
		return
	}

	a.clearLoginFailures(clientIP)
	token, err := a.CreateSessionToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session token", "server_error")
		return
	}
	setSessionCookie(w, r, token, a.ttl)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"token":                  token,
		"using_default_password": a.PasswordIsDefault(),
	})
}

// HandleLogout serves POST /panel/logout, revoking the caller's token and clearing the cookie.
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	for _, tok := range extractCandidateTokens(r) {
		a.RevokeToken(tok)
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleChangePassword serves POST /panel/password, requiring an authenticated panel session
// and atomically updating accounts/settings.json while preserving all other keys.
func (a *Auth) HandleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if !a.IsPanelOK(r) {
		writeError(w, http.StatusUnauthorized, "panel password required", "invalid_request_error")
		return
	}
	payload, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload", "invalid_request_error")
		return
	}

	current := asString(payload["current"])
	if current == "" {
		current = asString(payload["current_password"])
	}
	newPwd := asString(payload["new"])
	if newPwd == "" {
		newPwd = asString(payload["new_password"])
	}

	if !a.VerifyPassword(current) {
		writeError(w, http.StatusUnauthorized, "current password is wrong", "invalid_request_error")
		return
	}
	if utf8.RuneCountInString(newPwd) < 4 {
		writeError(w, http.StatusBadRequest, "new password must be at least 4 characters", "invalid_request_error")
		return
	}
	if err := a.SetPassword(newPwd); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save password: %v", err), "server_error")
		return
	}

	// Preserve the current browser tab's valid session token (v2.3.9) while revoking
	// all other sessions so concurrent polls on this tab never trigger spurious 401 logout.
	var curTok string
	for _, cand := range extractCandidateTokens(r) {
		if a.VerifySessionToken(cand) {
			curTok = cand
			break
		}
	}
	if newPwd != DefaultPanelPassword {
		a.RevokeOthers(curTok)
	}
	token, err := a.CreateSessionToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session token", "server_error")
		return
	}
	setSessionCookie(w, r, token, a.ttl)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"token":                  token,
		"using_default_password": newPwd == DefaultPanelPassword,
	})
}

func readJSONBody(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAuthBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAuthBodyBytes {
		return nil, errors.New("body too large")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"message":"marshal failed"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, msg, errType string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
}
