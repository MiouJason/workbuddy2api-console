package identity

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ProductDesktop = "workbuddy"
	ProductVSCode  = "vscode"
	ProductCLI     = "cli"

	ChatPath    = "/v2/chat/completions"
	RefreshPath = "/v2/plugin/auth/token/refresh"

	defaultDesktopVersionIntl  = "5.11.7"
	defaultDesktopVersionCN    = "5.11.3"
	defaultDesktopCLIVersion   = "2.176.0"
	defaultDesktopCLIVersionCN = "2.176.0"
	defaultVSCodeProductVer    = "4.12.39997873"
	defaultVSCodeIDEVer       = "1.119.0"
	defaultCLIVersion         = "2.168.2"
	defaultSDKVersion         = "6.25.0"
	defaultNodeVersion        = "v22.21.1"

	vscodePlatform    = "VSCode"
	vscodeProductName = "CodeBuddy"
	vscodeEnvID       = "production"
	cliAgentRuntime   = "other"

	cnChatBaseDefault = "https://copilot.tencent.com"

	maxPooledBufCap = 4 * 1024 * 1024
)

var versionDefaults = map[string]string{
	"desktop_intl":   defaultDesktopVersionIntl,
	"desktop_cn":     defaultDesktopVersionCN,
	"desktop_cli":    defaultDesktopCLIVersion,
	"vscode_product": defaultVSCodeProductVer,
	"vscode_ide":     defaultVSCodeIDEVer,
	"cli":            defaultCLIVersion,
	"sdk":            defaultSDKVersion,
	"node":           defaultNodeVersion,
}

var (
	bufPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
	gzipPool = sync.Pool{
		New: func() any {
			return gzip.NewWriter(io.Discard)
		},
	}
)

// HeaderPair represents a single HTTP header preserving exact original key casing.
type HeaderPair struct {
	Key   string
	Value string
}

// ChatHeaderOpts configures outbound chat request header generation.
type ChatHeaderOpts struct {
	Product        string
	Realm          string
	UID            string
	Token          string
	Domain         string
	EnterpriseID   string
	TenantID       string
	Department     string
	Model          string
	SessionKey     string
	TurnRequestID  string
	ConversationID string
	PrivateData    string
	DeviceToken    string
	Versions       map[string]string
	GzipBody       bool
}

// NormalizeProduct collapses product aliases into ProductDesktop, ProductVSCode, or ProductCLI.
func NormalizeProduct(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "workbuddy", "wb", "desktop":
		return ProductDesktop
	case "vscode", "vsc", "ide":
		return ProductVSCode
	case "cli", "codebuddy":
		return ProductCLI
	default:
		return ProductDesktop
	}
}

// DeriveID deterministically derives a dashed UUID-shaped device identifier
// from uid and salt, matching wb_fingerprint.derive_id byte-for-byte.
func DeriveID(uid, salt string) string {
	u := uid
	if u == "" {
		u = "anonymous"
	}
	sum := md5.Sum([]byte(salt + ":" + u))
	h := []byte(hex.EncodeToString(sum[:]))
	h[12] = '4'
	h[16] = 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// SessionID returns the stable per-account session identifier.
func SessionID(uid string) string {
	return DeriveID(uid, "session")
}

// GenerateRequestID generates a 32-character lowercase hex request ID (UUIDv4 without dashes).
func GenerateRequestID() string {
	b := newUUID4Bytes()
	return hex.EncodeToString(b[:])
}

// UUID7 generates an RFC 9562 UUIDv7 string in standard dashed lowercase form.
func UUID7() string {
	b := newUUID7Bytes()
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// NewMessageID generates a 32-character lowercase hex UUIDv7 without dashes.
func NewMessageID() string {
	b := newUUID7Bytes()
	return hex.EncodeToString(b[:])
}

// ConversationIDFor deterministically derives a dashed UUID conversation ID
// from (uid, sessionKey), matching wb_identity.conversation_id_for.
// Returns "" when sessionKey is blank.
func ConversationIDFor(uid, sessionKey string) string {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid + "|" + key))
	h := []byte(hex.EncodeToString(sum[:16]))
	h[12] = '4'
	h[16] = 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// EndpointFor returns (chatBaseURL, defaultXDomain) for the given realm and product.
// Respects WB_CN_CHAT_UPSTREAM for cn workbuddy/cli endpoints.
func EndpointFor(realm, product string) (baseURL, domain string) {
	p := NormalizeProduct(product)
	if realm == "cn" {
		if p == ProductVSCode {
			return "https://www.workbuddy.cn", "www.workbuddy.cn"
		}
		return cnChatBase(), "copilot.tencent.com"
	}
	return "https://www.workbuddy.ai", "www.workbuddy.ai"
}

// RealmOrigin returns the Origin URL for a realm.
func RealmOrigin(realm string) string {
	if realm == "cn" {
		return "https://www.codebuddy.cn"
	}
	return "https://www.workbuddy.ai"
}

// RealmBillingUA returns the lightweight billing User-Agent for a realm.
func RealmBillingUA(realm string, versions map[string]string) string {
	return "WorkBuddy/" + desktopVersion(realm, versions)
}

// ClientPlatform returns the lowercase OS platform token matching X-Client-Platform
// (windows / darwin / linux), matching v2.4.1 wb_identity._client_platform().
func ClientPlatform() string {
	name := strings.ToLower(strings.TrimSpace(identityOS()))
	switch name {
	case "macos", "darwin":
		return "darwin"
	case "windows", "win32":
		return "windows"
	case "":
		return "linux"
	default:
		return name
	}
}

// DesktopClientHeaders returns the outbound X-Client-* trio shared by CN (5.11.3+)
// and Intl (5.11.7+) desktop captures (v2.4.1).
func DesktopClientHeaders(realm string, versions map[string]string) []HeaderPair {
	prod := "workbuddy-ai"
	if strings.EqualFold(strings.TrimSpace(realm), "cn") {
		prod = "WorkBuddy"
	}
	return []HeaderPair{
		{Key: "X-Client-Version", Value: desktopVersion(realm, versions)},
		{Key: "X-Client-Platform", Value: ClientPlatform()},
		{Key: "X-Client-Product", Value: prod},
	}
}

// BuildChatHeaders constructs outbound chat headers matching wb_accounts.Account.headers(purpose="chat")
// and wb_identity.build_identity_headers() for workbuddy, vscode, and cli identities.
func BuildChatHeaders(opts ChatHeaderOpts) []HeaderPair {
	product := NormalizeProduct(opts.Product)
	isCN := opts.Realm == "cn"
	compat := product == ProductDesktop && desktopChatCompatEnabled()

	headers := make([]HeaderPair, 0, 32)
	set := func(key, value string) {
		for i := range headers {
			if headers[i].Key == key {
				headers[i].Value = value
				return
			}
		}
		headers = append(headers, HeaderPair{Key: key, Value: value})
	}

	// Base transport/browser headers (matching Account.headers(purpose="chat")).
	if product == ProductCLI || compat {
		set("Content-Type", "application/json")
		set("Accept", "application/json")
	} else {
		origin := RealmOrigin(opts.Realm)
		acceptLang := "en-US"
		if isCN {
			acceptLang = "zh-CN"
		}
		set("Content-Type", "application/json")
		set("Accept", "application/json, text/plain, */*")
		set("X-Requested-With", "XMLHttpRequest")
		set("Origin", origin)
		set("Referer", origin+"/")
		set("X-CodeBuddy-Request", "1")
		set("Accept-Language", acceptLang)
	}

	if opts.GzipBody {
		set("Content-Encoding", "gzip")
	}

	// Resolve IDs.
	explicitConv := strings.TrimSpace(opts.ConversationID)
	var conv string
	switch {
	case explicitConv != "":
		conv = explicitConv
	case product == ProductVSCode:
		conv = NewMessageID()
	case product == ProductCLI:
		if derived := ConversationIDFor(opts.UID, opts.SessionKey); derived != "" {
			conv = derived
		} else {
			conv = UUID7()
		}
	default:
		conv = UUID7()
	}

	msgID := NewMessageID()
	convReqID := NewMessageID()
	if product == ProductCLI {
		if tr := strings.TrimSpace(opts.TurnRequestID); tr != "" {
			convReqID = tr
		} else {
			convReqID = NewMessageID()
		}
	}

	uid := opts.UID
	if uid == "" {
		uid = "anonymous"
	}

	// Chat requests MUST always use endpoint_for(realm, product)[1] for X-Domain
	// (matching wb_identity.py verbatim), never an account's billing login domain
	// such as "www.codebuddy.cn" which would mismatch copilot.tencent.com.
	_, domain := EndpointFor(opts.Realm, product)

	switch product {
	case ProductDesktop:
		set("X-Agent-Intent", "craft")
		set("X-Agent-Purpose", "conversation")
		set("X-Agent-Type", "main")
		set("X-IDE-Name", "WorkBuddy")
		set("X-IDE-Type", "WorkBuddy")
		set("X-IDE-Version", desktopVersion(opts.Realm, opts.Versions))
		set("X-Private-Data", "true")
		set("X-Product", "SaaS")
		set("X-Domain", domain)
		set("User-Agent", desktopUA(opts.Realm, opts.Versions))
		for _, ch := range DesktopClientHeaders(opts.Realm, opts.Versions) {
			set(ch.Key, ch.Value)
		}
		set("X-User-Id", uid)
		set("Authorization", "Bearer "+opts.Token)
		set("X-Conversation-ID", conv)
		set("X-Conversation-Request-ID", convReqID)
		set("X-Root-Request-ID", convReqID)
		set("X-Conversation-Message-ID", msgID)
		set("X-Request-ID", msgID)
		appendTraceHeaders(set, compat)
		if compat {
			appendStainlessHeaders(set, opts.Versions, false)
			set("X-Agent-Runtime", "local-agent")
			set("baggage", fmt.Sprintf("buddyId=,buddyName=,codebuddy.session_id=%s,codebuddy.conversation_request_id=%s", conv, convReqID))
		}

	case ProductVSCode:
		set("X-Agent-Intent", "craft")
		set("X-Agent-Type", "main")
		set("X-IDE-Type", vscodePlatform)
		set("X-IDE-Name", vscodePlatform)
		set("X-IDE-Version", vscodeIDEVersion(opts.Versions))
		set("X-Product-Version", vscodeProductVersion(opts.Versions))
		set("X-Env-ID", vscodeEnvID)
		set("X-Product", "SaaS")
		set("X-Domain", domain)
		set("User-Agent", vscodeUA(opts.Versions))
		set("X-User-Id", uid)
		set("Authorization", "Bearer "+opts.Token)
		set("X-Request-Trace-Id", newUUID4String())
		set("X-Conversation-ID", conv)
		set("X-Conversation-Request-ID", convReqID)
		set("X-Conversation-Message-ID", msgID)
		set("X-Request-ID", convReqID)
		if opts.Model != "" {
			nowMs := strconv.FormatInt(time.Now().UnixMilli(), 10)
			set("X-Model-ID", opts.Model)
			set("monitor_promptPrepareStartTime", nowMs)
			set("monitor_httpSendTime", nowMs)
		}
		if !isCN {
			set("X-Private-Data", "true")
		}
		appendVSCodeTraceHeaders(set)

	default: // ProductCLI
		ideVer := cliVersion(opts.Versions)
		set("X-Agent-Intent", "craft")
		set("X-Agent-Purpose", "conversation")
		set("X-Agent-Runtime", cliAgentRuntime)
		set("X-Agent-Type", "main")
		set("X-IDE-Type", "CLI")
		set("X-IDE-Name", "CLI")
		set("X-IDE-Version", ideVer)
		set("X-Product", "SaaS")
		set("X-Domain", domain)
		set("User-Agent", fmt.Sprintf("CLI/%s CodeBuddy/%s", ideVer, ideVer))
		set("X-User-Id", uid)
		set("Authorization", "Bearer "+opts.Token)
		set("X-Conversation-ID", conv)
		set("X-Conversation-Request-ID", convReqID)
		set("X-Root-Request-ID", convReqID)
		set("X-Conversation-Message-ID", msgID)
		set("X-Request-ID", msgID)
		if opts.EnterpriseID != "" {
			set("X-Private-Data", "true")
		} else {
			set("X-Private-Data", "false")
		}
		appendStainlessHeaders(set, opts.Versions, true)
		appendTraceHeaders(set, true)
	}

	// Static API keys (ck_ / pt_) send both Authorization and X-API-Key.
	if strings.HasPrefix(opts.Token, "ck_") || strings.HasPrefix(opts.Token, "pt_") {
		set("X-API-Key", opts.Token)
	}

	if opts.EnterpriseID != "" {
		set("X-Enterprise-Id", opts.EnterpriseID)
		tenantID := opts.TenantID
		if tenantID == "" {
			tenantID = opts.EnterpriseID
		}
		set("X-Tenant-Id", tenantID)
	}

	if opts.Department != "" {
		set("X-Department-Info", opts.Department)
	}

	// Explicit operator override for X-Private-Data ("true" or "false").
	if pd := strings.ToLower(strings.TrimSpace(opts.PrivateData)); pd == "true" || pd == "false" {
		set("X-Private-Data", pd)
	}

	// Device token (CN non-CLI only) or VSCode non-enterprise fallback error header.
	var deviceToken string
	if isCN && product != ProductCLI {
		deviceToken = strings.TrimSpace(opts.DeviceToken)
	}
	if deviceToken != "" {
		set("X-Device-Token", deviceToken)
	} else if product == ProductVSCode && opts.EnterpriseID == "" {
		set("X-Device-Token-Error", "sdk_not_initialized")
	}

	return headers
}

// GzipBody compresses data with gzip using pooled writers/buffers and mtime=0
// so identical inputs produce deterministic output bytes.
func GzipBody(data []byte) ([]byte, error) {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()

	gz := gzipPool.Get().(*gzip.Writer)
	gz.Reset(buf)
	gz.Header.ModTime = time.Unix(0, 0)

	_, writeErr := gz.Write(data)
	closeErr := gz.Close()

	var out []byte
	if writeErr == nil && closeErr == nil {
		out = make([]byte, buf.Len())
		copy(out, buf.Bytes())
	}

	gz.Reset(io.Discard)
	gzipPool.Put(gz)

	if buf.Cap() <= maxPooledBufCap {
		buf.Reset()
		bufPool.Put(buf)
	}

	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func appendTraceHeaders(set func(key, value string), withParent bool) {
	trace := NewMessageID()
	span := randomHex(8)
	set("X-Trace-ID", trace)
	set("traceparent", fmt.Sprintf("00-%s-%s-01", trace, span))
	if withParent {
		parent := randomHex(8)
		set("b3", fmt.Sprintf("%s-%s-1-%s", trace, span, parent))
		set("X-B3-TraceId", trace)
		set("X-B3-SpanId", span)
		set("X-B3-Sampled", "1")
		set("X-B3-ParentSpanId", parent)
		return
	}
	set("b3", fmt.Sprintf("%s-%s-1", trace, span))
	set("X-B3-TraceId", trace)
	set("X-B3-SpanId", span)
	set("X-B3-Sampled", "1")
}

func appendVSCodeTraceHeaders(set func(key, value string)) {
	trace := NewMessageID()
	span := randomHex(8)
	parent := randomHex(8)
	set("X-Trace-ID", trace)
	set("b3", fmt.Sprintf("%s-%s-1-%s", trace, span, parent))
	set("X-B3-TraceId", trace)
	set("X-B3-ParentSpanId", parent)
	set("X-B3-SpanId", span)
	set("X-B3-Sampled", "1")
}

func appendStainlessHeaders(set func(key, value string), versions map[string]string, includeTimeout bool) {
	set("x-stainless-lang", "js")
	set("x-stainless-package-version", versionFor("sdk", versions))
	set("x-stainless-os", identityOS())
	set("x-stainless-arch", identityArch())
	set("x-stainless-runtime", "node")
	set("x-stainless-runtime-version", nodeVersion(versions))
	set("x-stainless-retry-count", "0")
	if includeTimeout {
		set("x-stainless-timeout", "1200")
	}
}

func versionFor(key string, versions map[string]string) string {
	if versions != nil {
		if v := strings.TrimSpace(versions[key]); v != "" {
			return v
		}
	}
	return versionDefaults[key]
}

func desktopVersion(realm string, versions map[string]string) string {
	if realm == "cn" {
		return versionFor("desktop_cn", versions)
	}
	return versionFor("desktop_intl", versions)
}

func desktopUA(realm string, versions map[string]string) string {
	app := desktopVersion(realm, versions)
	var cli string
	if realm == "cn" && (versions == nil || strings.TrimSpace(versions["desktop_cli"]) == "") {
		cli = defaultDesktopCLIVersionCN
	} else {
		cli = versionFor("desktop_cli", versions)
	}
	prod := "workbuddy-ai"
	if realm == "cn" {
		prod = "WorkBuddy"
	}
	return fmt.Sprintf("WorkBuddy/%s %s/%s CLI/%s", app, prod, app, cli)
}

// DesktopChatCompatEnabled reports whether desktop chat compat mode is enabled via env.
func DesktopChatCompatEnabled() bool {
	return desktopChatCompatEnabled()
}

// InjectConversationFields attaches conversationRequestId to the last user message
// without mutating the input map (matching v2.1.5 wb_identity.inject_conversation_fields).
func InjectConversationFields(body map[string]any, convReqID string) map[string]any {
	reqID := strings.TrimSpace(convReqID)
	if body == nil || reqID == "" {
		return body
	}
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return body
	}
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if m, ok := msgs[i].(map[string]any); ok {
			if role, _ := m["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
				lastUser = i
				break
			}
		}
	}
	if lastUser < 0 {
		return body
	}
	cur := msgs[lastUser].(map[string]any)
	if ex, ok := cur["conversationRequestId"].(string); ok && strings.TrimSpace(ex) != "" {
		return body
	}
	out := make(map[string]any, len(body))
	for k, v := range body {
		out[k] = v
	}
	newMsgs := make([]any, len(msgs))
	copy(newMsgs, msgs)
	updated := make(map[string]any, len(cur)+1)
	for k, v := range cur {
		updated[k] = v
	}
	updated["conversationRequestId"] = reqID
	newMsgs[lastUser] = updated
	out["messages"] = newMsgs
	return out
}

func vscodeIDEVersion(versions map[string]string) string {
	if versions != nil {
		if v := strings.TrimSpace(versions["vscode_ide"]); v != "" {
			return v
		}
	}
	if env := strings.TrimSpace(os.Getenv("WB_VSCODE_IDE_VERSION")); env != "" {
		return env
	}
	return defaultVSCodeIDEVer
}

func vscodeProductVersion(versions map[string]string) string {
	return versionFor("vscode_product", versions)
}

func vscodeUA(versions map[string]string) string {
	return fmt.Sprintf("%s/%s %s/%s", vscodePlatform, vscodeIDEVersion(versions), vscodeProductName, vscodeProductVersion(versions))
}

func cliVersion(versions map[string]string) string {
	return versionFor("cli", versions)
}

func nodeVersion(versions map[string]string) string {
	if versions != nil {
		if v := strings.TrimSpace(versions["node"]); v != "" {
			return v
		}
	}
	if env := strings.TrimSpace(os.Getenv("WB_IDENTITY_NODE_VERSION")); env != "" {
		return env
	}
	return defaultNodeVersion
}

func identityOS() string {
	if override := strings.TrimSpace(os.Getenv("WB_IDENTITY_OS")); override != "" {
		return override
	}
	switch runtime.GOOS {
	case "windows":
		return "Windows"
	case "darwin":
		return "MacOS"
	case "linux":
		return "Linux"
	default:
		if runtime.GOOS != "" {
			return runtime.GOOS
		}
		return "Linux"
	}
}

func identityArch() string {
	if override := strings.TrimSpace(os.Getenv("WB_IDENTITY_ARCH")); override != "" {
		return override
	}
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "ia32"
	default:
		if runtime.GOARCH != "" {
			return runtime.GOARCH
		}
		return "x64"
	}
}

func desktopChatCompatEnabled() bool {
	return strings.TrimSpace(os.Getenv("WB_DESKTOP_CHAT_COMPAT")) == "1"
}

func cnChatBase() string {
	raw := strings.TrimSpace(os.Getenv("WB_CN_CHAT_UPSTREAM"))
	if raw == "" {
		return cnChatBaseDefault
	}
	base := strings.TrimRight(raw, "/")
	scheme, host, ok := strings.Cut(base, "://")
	if !ok || (scheme != "http" && scheme != "https") || host == "" {
		return cnChatBaseDefault
	}
	return base
}

func randomHex(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID4Bytes() [16]byte {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return b
}

func newUUID4String() string {
	b := newUUID4Bytes()
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func newUUID7Bytes() [16]byte {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return b
}
