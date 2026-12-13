package identity

import (
	"bytes"
	"compress/gzip"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var (
	dashedUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hex32Re      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex16Re      = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

func headersToMap(t *testing.T, pairs []HeaderPair) map[string]string {
	t.Helper()
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if _, exists := m[p.Key]; exists {
			t.Errorf("duplicate header key emitted: %q", p.Key)
		}
		m[p.Key] = p.Value
	}
	return m
}

func TestNormalizeProduct(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"workbuddy", ProductDesktop},
		{"WB", ProductDesktop},
		{"desktop", ProductDesktop},
		{"vscode", ProductVSCode},
		{"vsc", ProductVSCode},
		{"IDE", ProductVSCode},
		{"cli", ProductCLI},
		{"CodeBuddy", ProductCLI},
		{"", ProductDesktop},
		{"unknown", ProductDesktop},
	}
	for _, tc := range tests {
		if got := NormalizeProduct(tc.in); got != tc.want {
			t.Errorf("NormalizeProduct(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDeriveIDAndSessionIDParity(t *testing.T) {
	// Exact outputs verified against wb_fingerprint.derive_id in Python.
	tests := []struct {
		uid  string
		salt string
		want string
	}{
		{"", "machine", "fc1f3f60-3c8b-4dc0-a839-42ea0169ab1e"},
		{"user-123", "machine", "7ed99a5c-40e7-4ee3-adcb-6a309445d0bb"},
		{"user-123", "session", "0069cdeb-59ad-40c4-a920-aef7603149c6"},
		{"u_abc", "custom", "8904b4ef-f44d-49aa-af61-89f6b8d2bd5a"},
	}
	for _, tc := range tests {
		got := DeriveID(tc.uid, tc.salt)
		if got != tc.want {
			t.Errorf("DeriveID(%q, %q) = %q, want %q", tc.uid, tc.salt, got, tc.want)
		}
	}
	if got := SessionID("user-123"); got != "0069cdeb-59ad-40c4-a920-aef7603149c6" {
		t.Fatalf("SessionID(user-123) = %q", got)
	}
}

func TestConversationIDForParity(t *testing.T) {
	// Exact outputs verified against wb_identity.conversation_id_for in Python.
	tests := []struct {
		uid        string
		sessionKey string
		want       string
	}{
		{"user-123", "sess-abc", "e704698c-ab6d-42c9-a518-3d162bc673e2"},
		{"", "sess-abc", "ba6724ea-1f2d-436e-a4b7-78530f5fc140"},
		{"user-123", "  sess-abc  ", "e704698c-ab6d-42c9-a518-3d162bc673e2"},
		{"user-123", "", ""},
		{"user-123", "   ", ""},
	}
	for _, tc := range tests {
		got := ConversationIDFor(tc.uid, tc.sessionKey)
		if got != tc.want {
			t.Errorf("ConversationIDFor(%q, %q) = %q, want %q", tc.uid, tc.sessionKey, got, tc.want)
		}
	}
}

func TestPythonLiveParity(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	cmd := exec.Command("python3", "-c",
		`import sys; sys.path.insert(0, "/root/workbuddy2api-hub"); `+
			`import wb_fingerprint, wb_identity; `+
			`print(wb_fingerprint.derive_id("acct-42", "machine")); `+
			`print(wb_fingerprint.session_id("acct-42")); `+
			`print(wb_identity.conversation_id_for("acct-42", "conv-key-99"))`)
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("python parity script skipped: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		t.Fatalf("unexpected python output: %q", string(out))
	}
	if got := DeriveID("acct-42", "machine"); got != lines[0] {
		t.Fatalf("DeriveID mismatch: go=%q python=%q", got, lines[0])
	}
	if got := SessionID("acct-42"); got != lines[1] {
		t.Fatalf("SessionID mismatch: go=%q python=%q", got, lines[1])
	}
	if got := ConversationIDFor("acct-42", "conv-key-99"); got != lines[2] {
		t.Fatalf("ConversationIDFor mismatch: go=%q python=%q", got, lines[2])
	}
}

func TestIDGenerators(t *testing.T) {
	req1 := GenerateRequestID()
	req2 := GenerateRequestID()
	if !hex32Re.MatchString(req1) || !hex32Re.MatchString(req2) || req1 == req2 {
		t.Fatalf("GenerateRequestID invalid: %q, %q", req1, req2)
	}

	u1 := UUID7()
	u2 := UUID7()
	if !dashedUUIDRe.MatchString(u1) || u1 == u2 {
		t.Fatalf("UUID7 invalid: %q, %q", u1, u2)
	}
	if u1[14] != '7' {
		t.Fatalf("UUID7 version nibble = %c, want 7 (%q)", u1[14], u1)
	}
	if !strings.ContainsRune("89ab", rune(u1[19])) {
		t.Fatalf("UUID7 variant nibble = %c, want 8/9/a/b (%q)", u1[19], u1)
	}

	m1 := NewMessageID()
	if !hex32Re.MatchString(m1) || m1[12] != '7' || !strings.ContainsRune("89ab", rune(m1[16])) {
		t.Fatalf("NewMessageID invalid UUIDv7 hex: %q", m1)
	}
}

func TestEndpointOriginAndBillingUA(t *testing.T) {
	t.Setenv("WB_CN_CHAT_UPSTREAM", "")

	base, dom := EndpointFor("intl", ProductDesktop)
	if base != "https://www.workbuddy.ai" || dom != "www.workbuddy.ai" {
		t.Fatalf("intl desktop = (%q, %q)", base, dom)
	}
	base, dom = EndpointFor("cn", ProductDesktop)
	if base != "https://copilot.tencent.com" || dom != "copilot.tencent.com" {
		t.Fatalf("cn desktop = (%q, %q)", base, dom)
	}
	base, dom = EndpointFor("cn", ProductVSCode)
	if base != "https://www.workbuddy.cn" || dom != "www.workbuddy.cn" {
		t.Fatalf("cn vscode = (%q, %q)", base, dom)
	}
	base, dom = EndpointFor("cn", ProductCLI)
	if base != "https://copilot.tencent.com" || dom != "copilot.tencent.com" {
		t.Fatalf("cn cli = (%q, %q)", base, dom)
	}

	// WB_CN_CHAT_UPSTREAM override affects base URL for cn desktop/cli, keeps X-Domain copilot.tencent.com.
	t.Setenv("WB_CN_CHAT_UPSTREAM", "https://www.workbuddy.cn/")
	base, dom = EndpointFor("cn", ProductCLI)
	if base != "https://www.workbuddy.cn" || dom != "copilot.tencent.com" {
		t.Fatalf("cn cli with env override = (%q, %q)", base, dom)
	}
	base, dom = EndpointFor("cn", ProductVSCode)
	if base != "https://www.workbuddy.cn" || dom != "www.workbuddy.cn" {
		t.Fatalf("cn vscode with env override = (%q, %q)", base, dom)
	}

	// Invalid WB_CN_CHAT_UPSTREAM falls back to default.
	t.Setenv("WB_CN_CHAT_UPSTREAM", "ftp://bad.example.com")
	base, _ = EndpointFor("cn", ProductDesktop)
	if base != "https://copilot.tencent.com" {
		t.Fatalf("invalid env fallback = %q", base)
	}

	if got := RealmOrigin("cn"); got != "https://www.codebuddy.cn" {
		t.Fatalf("RealmOrigin(cn) = %q", got)
	}
	if got := RealmOrigin("intl"); got != "https://www.workbuddy.ai" {
		t.Fatalf("RealmOrigin(intl) = %q", got)
	}

	if got := RealmBillingUA("intl", nil); got != "WorkBuddy/5.11.7" {
		t.Fatalf("RealmBillingUA(intl) = %q", got)
	}
	if got := RealmBillingUA("cn", nil); got != "WorkBuddy/5.11.3" {
		t.Fatalf("RealmBillingUA(cn) = %q", got)
	}
	if got := RealmBillingUA("cn", map[string]string{"desktop_cn": "6.0.0"}); got != "WorkBuddy/6.0.0" {
		t.Fatalf("RealmBillingUA(cn override) = %q", got)
	}
}

func TestBuildChatHeadersDesktop(t *testing.T) {
	t.Setenv("WB_DESKTOP_CHAT_COMPAT", "")
	pairs := BuildChatHeaders(ChatHeaderOpts{
		Product:     ProductDesktop,
		Realm:       "cn",
		UID:         "u-cn",
		Token:       "ck_abc.123",
		DeviceToken: "dt-cn-xyz",
		GzipBody:    true,
	})
	m := headersToMap(t, pairs)

	if m["Content-Encoding"] != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip, got %q", m["Content-Encoding"])
	}
	if m["Origin"] != "https://www.codebuddy.cn" || m["Referer"] != "https://www.codebuddy.cn/" {
		t.Fatalf("Origin/Referer = %q / %q", m["Origin"], m["Referer"])
	}
	if m["Accept-Language"] != "zh-CN" || m["X-Requested-With"] != "XMLHttpRequest" {
		t.Fatalf("browser headers mismatch: %+v", m)
	}
	if m["User-Agent"] != "WorkBuddy/5.11.3 WorkBuddy/5.11.3 CLI/2.176.0" {
		t.Fatalf("Desktop CN UA = %q", m["User-Agent"])
	}
	if m["X-IDE-Version"] != "5.11.3" || m["X-IDE-Name"] != "WorkBuddy" || m["X-IDE-Type"] != "WorkBuddy" {
		t.Fatalf("Desktop IDE headers mismatch")
	}
	if m["X-API-Key"] != "ck_abc.123" || m["Authorization"] != "Bearer ck_abc.123" {
		t.Fatalf("static API key headers mismatch")
	}
	if m["X-Device-Token"] != "dt-cn-xyz" {
		t.Fatalf("X-Device-Token = %q, want dt-cn-xyz", m["X-Device-Token"])
	}
	if m["X-Request-ID"] != m["X-Conversation-Message-ID"] {
		t.Fatalf("Desktop X-Request-ID must equal X-Conversation-Message-ID")
	}
	if m["X-Root-Request-ID"] != m["X-Conversation-Request-ID"] {
		t.Fatalf("Desktop X-Root-Request-ID must equal X-Conversation-Request-ID")
	}
	if !dashedUUIDRe.MatchString(m["X-Conversation-ID"]) {
		t.Fatalf("Desktop X-Conversation-ID not dashed UUID: %q", m["X-Conversation-ID"])
	}
	if _, hasParent := m["X-B3-ParentSpanId"]; hasParent {
		t.Fatalf("Desktop non-compat should not send X-B3-ParentSpanId")
	}
	if strings.Count(m["b3"], "-") != 2 {
		t.Fatalf("Desktop non-compat b3 should have 3 segments, got %q", m["b3"])
	}

	// Intl desktop must NOT send X-Device-Token even when DeviceToken is supplied.
	intlM := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product:     ProductDesktop,
		Realm:       "intl",
		UID:         "u-intl",
		Token:       "jwt-token",
		DeviceToken: "dt-should-not-send",
	}))
	if _, ok := intlM["X-Device-Token"]; ok {
		t.Fatalf("intl desktop must not send X-Device-Token")
	}
	if _, ok := intlM["X-API-Key"]; ok {
		t.Fatalf("non ck_/pt_ token must not send X-API-Key")
	}
	if intlM["User-Agent"] != "WorkBuddy/5.11.7 workbuddy-ai/5.11.7 CLI/2.176.0" {
		t.Fatalf("Desktop intl UA = %q", intlM["User-Agent"])
	}

	// WB_DESKTOP_CHAT_COMPAT=1 enables SDK profile without x-stainless-timeout,
	// plus v2.1.5 X-Agent-Runtime & baggage headers.
	t.Setenv("WB_DESKTOP_CHAT_COMPAT", "1")
	compatM := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product: ProductDesktop,
		Realm:   "intl",
		UID:     "u-intl",
		Token:   "jwt",
	}))
	if _, hasOrigin := compatM["Origin"]; hasOrigin {
		t.Fatalf("compat desktop should omit browser Origin")
	}
	if compatM["x-stainless-lang"] != "js" {
		t.Fatalf("compat desktop missing x-stainless-lang")
	}
	if _, hasTimeout := compatM["x-stainless-timeout"]; hasTimeout {
		t.Fatalf("compat desktop must omit x-stainless-timeout")
	}
	if compatM["X-Agent-Runtime"] != "local-agent" {
		t.Fatalf("compat desktop X-Agent-Runtime = %q, want local-agent", compatM["X-Agent-Runtime"])
	}
	if !strings.Contains(compatM["baggage"], "codebuddy.session_id=") {
		t.Fatalf("compat desktop missing baggage header: %q", compatM["baggage"])
	}
	if !hex16Re.MatchString(compatM["X-B3-ParentSpanId"]) {
		t.Fatalf("compat desktop missing X-B3-ParentSpanId")
	}
}

func TestBuildChatHeadersVSCode(t *testing.T) {
	// VSCode intl personal -> X-Private-Data=true, X-Device-Token-Error=sdk_not_initialized, model headers present.
	m := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product: ProductVSCode,
		Realm:   "intl",
		UID:     "u-vsc",
		Token:   "tok",
		Model:   "claude-sonnet-4",
	}))
	if m["User-Agent"] != "VSCode/1.119.0 CodeBuddy/4.12.39997873" {
		t.Fatalf("VSCode UA = %q", m["User-Agent"])
	}
	if m["X-IDE-Type"] != "VSCode" || m["X-Product-Version"] != "4.12.39997873" || m["X-Env-ID"] != "production" {
		t.Fatalf("VSCode identity headers mismatch")
	}
	if !dashedUUIDRe.MatchString(m["X-Request-Trace-Id"]) {
		t.Fatalf("X-Request-Trace-Id not dashed UUID: %q", m["X-Request-Trace-Id"])
	}
	if !hex32Re.MatchString(m["X-Conversation-ID"]) {
		t.Fatalf("VSCode X-Conversation-ID should be 32 hex, got %q", m["X-Conversation-ID"])
	}
	if m["X-Request-ID"] != m["X-Conversation-Request-ID"] {
		t.Fatalf("VSCode X-Request-ID must equal X-Conversation-Request-ID")
	}
	if _, hasRoot := m["X-Root-Request-ID"]; hasRoot {
		t.Fatalf("VSCode primary chat must not send X-Root-Request-ID")
	}
	if m["X-Model-ID"] != "claude-sonnet-4" || m["monitor_promptPrepareStartTime"] == "" || m["monitor_httpSendTime"] == "" {
		t.Fatalf("VSCode model headers missing")
	}
	if m["X-Private-Data"] != "true" {
		t.Fatalf("VSCode intl X-Private-Data = %q, want true", m["X-Private-Data"])
	}
	if _, hasTP := m["traceparent"]; hasTP {
		t.Fatalf("VSCode must not send traceparent")
	}
	if strings.Count(m["b3"], "-") != 3 || !hex16Re.MatchString(m["X-B3-ParentSpanId"]) {
		t.Fatalf("VSCode b3/parent span invalid: b3=%q parent=%q", m["b3"], m["X-B3-ParentSpanId"])
	}
	if m["X-Device-Token-Error"] != "sdk_not_initialized" {
		t.Fatalf("VSCode non-enterprise without token must emit X-Device-Token-Error")
	}

	// VSCode CN omits X-Private-Data when auto, and sends X-Private-Data when explicitly overridden.
	cnAuto := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product:     ProductVSCode,
		Realm:       "cn",
		UID:         "u-vsc",
		Token:       "tok",
		DeviceToken: "real-cn-dt",
		PrivateData: "auto",
	}))
	if _, exists := cnAuto["X-Private-Data"]; exists {
		t.Fatalf("VSCode CN auto should omit X-Private-Data")
	}
	if cnAuto["X-Device-Token"] != "real-cn-dt" {
		t.Fatalf("VSCode CN with token should send X-Device-Token")
	}
	if _, exists := cnAuto["X-Device-Token-Error"]; exists {
		t.Fatalf("VSCode CN with real token must not send X-Device-Token-Error")
	}

	cnForced := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product:      ProductVSCode,
		Realm:        "cn",
		UID:          "u-vsc",
		Token:        "tok",
		EnterpriseID: "ent-1",
		PrivateData:  "false",
	}))
	if cnForced["X-Private-Data"] != "false" {
		t.Fatalf("VSCode CN explicit private_data=false not applied")
	}
	if _, exists := cnForced["X-Device-Token-Error"]; exists {
		t.Fatalf("VSCode enterprise account must not send X-Device-Token-Error")
	}
}

func TestBuildChatHeadersCLI(t *testing.T) {
	t.Setenv("WB_IDENTITY_OS", "Linux")
	t.Setenv("WB_IDENTITY_ARCH", "x64")

	pairs := BuildChatHeaders(ChatHeaderOpts{
		Product:       ProductCLI,
		Realm:         "intl",
		UID:           "user-123",
		Token:         "pt_secret_key",
		EnterpriseID:  "ent-9",
		TenantID:      "ten-9",
		Department:    "eng",
		SessionKey:    "sess-abc",
		TurnRequestID: "turn-req-001",
		DeviceToken:   "ignored-for-cli",
		Versions: map[string]string{
			"cli":  "2.199.0",
			"sdk":  "6.30.0",
			"node": "v22.99.0",
		},
		GzipBody: true,
	})
	m := headersToMap(t, pairs)

	// No browser headers for CLI.
	for _, forbidden := range []string{"Origin", "Referer", "X-Requested-With", "X-CodeBuddy-Request", "Accept-Language", "X-Device-Token", "X-Device-Token-Error"} {
		if _, exists := m[forbidden]; exists {
			t.Errorf("CLI must not send %q", forbidden)
		}
	}
	if m["Accept"] != "application/json" || m["Content-Type"] != "application/json" || m["Content-Encoding"] != "gzip" {
		t.Fatalf("CLI base headers mismatch")
	}
	if m["User-Agent"] != "CLI/2.199.0 CodeBuddy/2.199.0" || m["X-IDE-Version"] != "2.199.0" || m["X-Agent-Runtime"] != "other" {
		t.Fatalf("CLI identity headers mismatch: UA=%q", m["User-Agent"])
	}
	if m["X-Conversation-ID"] != "e704698c-ab6d-42c9-a518-3d162bc673e2" {
		t.Fatalf("CLI X-Conversation-ID = %q, want derived parity value", m["X-Conversation-ID"])
	}
	if m["X-Conversation-Request-ID"] != "turn-req-001" || m["X-Root-Request-ID"] != "turn-req-001" {
		t.Fatalf("CLI turn request IDs mismatch")
	}
	if m["X-Request-ID"] != m["X-Conversation-Message-ID"] {
		t.Fatalf("CLI X-Request-ID must equal X-Conversation-Message-ID")
	}
	if m["X-Private-Data"] != "true" {
		t.Fatalf("CLI enterprise default X-Private-Data = %q, want true", m["X-Private-Data"])
	}
	if m["X-API-Key"] != "pt_secret_key" {
		t.Fatalf("CLI pt_ token must set X-API-Key")
	}
	if m["X-Enterprise-Id"] != "ent-9" || m["X-Tenant-Id"] != "ten-9" || m["X-Department-Info"] != "eng" {
		t.Fatalf("enterprise/department headers mismatch")
	}

	// Exact lowercase x-stainless-* keys.
	wantStainless := map[string]string{
		"x-stainless-lang":            "js",
		"x-stainless-package-version": "6.30.0",
		"x-stainless-os":              "Linux",
		"x-stainless-arch":            "x64",
		"x-stainless-runtime":         "node",
		"x-stainless-runtime-version": "v22.99.0",
		"x-stainless-retry-count":     "0",
		"x-stainless-timeout":         "1200",
	}
	for k, want := range wantStainless {
		if m[k] != want {
			t.Errorf("header %q = %q, want %q", k, m[k], want)
		}
	}
	if !strings.HasPrefix(m["traceparent"], "00-") || strings.Count(m["b3"], "-") != 3 {
		t.Fatalf("CLI trace headers mismatch: traceparent=%q b3=%q", m["traceparent"], m["b3"])
	}

	// Personal CLI defaults X-Private-Data to false.
	personalM := headersToMap(t, BuildChatHeaders(ChatHeaderOpts{
		Product: ProductCLI,
		Realm:   "cn",
		UID:     "u-personal",
		Token:   "jwt",
	}))
	if personalM["X-Private-Data"] != "false" {
		t.Fatalf("CLI personal default X-Private-Data = %q, want false", personalM["X-Private-Data"])
	}
}

func TestGzipBodyDeterministicAndConcurrent(t *testing.T) {
	payload := []byte(`{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hello workbuddy"}]}`)

	gz1, err := GzipBody(payload)
	if err != nil {
		t.Fatalf("GzipBody error: %v", err)
	}
	gz2, err := GzipBody(payload)
	if err != nil {
		t.Fatalf("GzipBody second call error: %v", err)
	}
	if !bytes.Equal(gz1, gz2) {
		t.Fatalf("GzipBody output not deterministic")
	}
	// Gzip header bytes 4..7 are MTIME (little-endian uint32); must be 0.
	if len(gz1) < 10 || gz1[4] != 0 || gz1[5] != 0 || gz1[6] != 0 || gz1[7] != 0 {
		t.Fatalf("GzipBody MTIME bytes = %v, want [0 0 0 0]", gz1[4:8])
	}

	r, err := gzip.NewReader(bytes.NewReader(gz1))
	if err != nil {
		t.Fatalf("gzip.NewReader error: %v", err)
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("gzip read error: %v", err)
	}
	_ = r.Close()
	if !bytes.Equal(decoded, payload) {
		t.Fatalf("round-trip mismatch: got %q, want %q", decoded, payload)
	}

	// Concurrent pool safety check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				out, err := GzipBody(payload)
				if err != nil || !bytes.Equal(out, gz1) {
					t.Errorf("concurrent GzipBody mismatch or err=%v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
