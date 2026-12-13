package admin

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"workbuddy2api-go/internal/catalog"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/logbus"
)

const (
	agentModelsKey        = "agent_models"
	agentModelSelectAlias = "agent_model_selection"
	maxAgentModels        = 200
)

var modelEmbeddingClients = []string{"crush", "dsh", "opencode", "zcode"}

type agentClientSpec struct {
	ID       string
	Label    string
	Desc     string
	Protocol string
	Binary   string
	Config   string
}

var knownAgentClients = []agentClientSpec{
	{
		ID:       "claude-code",
		Label:    "Claude Code",
		Desc:     "Anthropic CLI coding agent",
		Protocol: "anthropic",
		Binary:   "claude",
		Config:   "~/.claude/settings.json",
	},
	{
		ID:       "codex",
		Label:    "Codex CLI",
		Desc:     "OpenAI Codex terminal agent",
		Protocol: "openai",
		Binary:   "codex",
		Config:   "~/.codex/config.toml",
	},
	{
		ID:       "opencode",
		Label:    "OpenCode",
		Desc:     "Open-source terminal coding agent",
		Protocol: "openai",
		Binary:   "opencode",
		Config:   "~/.config/opencode/opencode.json",
	},
	{
		ID:       "dsh",
		Label:    "DSH",
		Desc:     "DeepSeek Harness CLI",
		Protocol: "openai",
		Binary:   "dsh",
		Config:   "~/.dsh/config.json",
	},
	{
		ID:       "crush",
		Label:    "Crush",
		Desc:     "Charmbracelet Crush terminal agent",
		Protocol: "openai",
		Binary:   "crush",
		Config:   "~/.config/crush/crush.json",
	},
}

// MiscHandler serves /agents/*, /updates/*, /console/*, and disabled /codearts/* stubs.
type MiscHandler struct {
	accountsDir string
	store       *config.Store
	catalog     *catalog.Manager
	logBus      *logbus.Bus
	version     string
	repoDir     string

	mu sync.Mutex
}

// NewMiscHandler constructs a MiscHandler.
func NewMiscHandler(
	accountsDir string,
	store *config.Store,
	cat *catalog.Manager,
	logBus *logbus.Bus,
) *MiscHandler {
	return &MiscHandler{
		accountsDir: accountsDir,
		store:       store,
		catalog:     cat,
		logBus:      logBus,
		version:     GatewayVersion,
		repoDir:     filepath.Dir(accountsDir),
	}
}

// WithVersion sets the version string reported by /updates endpoints.
func (m *MiscHandler) WithVersion(v string) *MiscHandler {
	if strings.TrimSpace(v) != "" {
		m.version = strings.TrimSpace(v)
	}
	return m
}

// WithRepoDir sets the root directory used to locate wb_agents.py for GET /agents/cli.
func (m *MiscHandler) WithRepoDir(dir string) *MiscHandler {
	if strings.TrimSpace(dir) != "" {
		m.repoDir = strings.TrimSpace(dir)
	}
	return m
}

func (m *MiscHandler) settingsPath() string {
	return filepath.Join(m.accountsDir, "settings.json")
}

func (m *MiscHandler) logf(level, tag, format string, args ...any) {
	if m.logBus != nil {
		m.logBus.Logf(level, tag, format, args...)
	}
}

func (m *MiscHandler) agentsClientAllowed(r *http.Request) bool {
	if r == nil {
		return true
	}
	// If running in container/server mode behind a proxy or from non-loopback, treat as remote.
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" {
		return false
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return strings.EqualFold(host, "localhost")
	}
	return ip.IsLoopback()
}

func (m *MiscHandler) baseURLHint(r *http.Request) string {
	if r != nil && strings.TrimSpace(r.Host) != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return fmt.Sprintf("%s://%s/v1", scheme, r.Host)
	}
	return "http://127.0.0.1:8787/v1"
}

func (m *MiscHandler) loadAgentModelSelection() ([]string, bool) {
	raw, _ := readJSONMapFile(m.settingsPath())
	for _, key := range []string{agentModelsKey, agentModelSelectAlias} {
		if list, ok := raw[key].([]any); ok {
			return cleanAgentModelList(list), true
		}
	}
	return []string{}, false
}

func (m *MiscHandler) saveAgentModelSelection(models []any) ([]string, error) {
	cleaned := cleanAgentModelList(models)
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := readJSONMapFile(m.settingsPath())
	if err != nil {
		return nil, err
	}
	data[agentModelsKey] = cleaned
	data[agentModelSelectAlias] = cleaned
	if err := writeJSONMapAtomic(m.accountsDir, m.settingsPath(), data); err != nil {
		return nil, err
	}
	return cleaned, nil
}

func cleanAgentModelList(raw []any) []string {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			continue
		}
		mid := strings.TrimSpace(s)
		if mid == "" || seen[mid] {
			continue
		}
		seen[mid] = true
		out = append(out, mid)
		if len(out) >= maxAgentModels {
			break
		}
	}
	return out
}

func detectLocalAgentClients() []map[string]any {
	homeDir, _ := os.UserHomeDir()
	out := make([]map[string]any, 0, len(knownAgentClients))
	for _, spec := range knownAgentClients {
		_, binErr := exec.LookPath(spec.Binary)
		installed := binErr == nil

		cfgPath := spec.Config
		if homeDir != "" && strings.HasPrefix(cfgPath, "~/") {
			cfgPath = filepath.Join(homeDir, cfgPath[2:])
		}
		configured := false
		if cfgPath != "" {
			if _, statErr := os.Stat(cfgPath); statErr == nil {
				configured = true
			}
		}

		out = append(out, map[string]any{
			"id":           spec.ID,
			"label":        spec.Label,
			"desc":         spec.Desc,
			"protocol":     spec.Protocol,
			"config_paths": []string{cfgPath},
			"installed":    installed,
			"detected":     installed,
			"configured":   configured,
			"applied":      nil,
		})
	}
	return out
}

// --- /agents/* handlers ---

// HandleAgentsAvailable serves GET /agents/available.
func (m *MiscHandler) HandleAgentsAvailable(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": m.agentsClientAllowed(r),
	})
}

// HandleAgentsOverview serves GET /agents.
func (m *MiscHandler) HandleAgentsOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if !m.agentsClientAllowed(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"reason":  "agent config is only available from the machine running the gateway",
			"clients": []any{},
			"models":  []any{},
			"keys":    []any{},
			"gateway": map[string]any{"base_url": m.baseURLHint(r)},
		})
		return
	}

	rawSettings, _ := readJSONMapFile(m.settingsPath())
	keys := make([]map[string]any, 0)
	for _, entry := range loadNormalizedAPIKeys(rawSettings, false) {
		if entry.Enabled {
			keys = append(keys, map[string]any{
				"id":      entry.ID,
				"name":    entry.Name,
				"realm":   entry.Realm,
				"enabled": true,
			})
		}
	}

	var snap *config.Settings
	if m.store != nil {
		snap = m.store.Snapshot()
	}
	realm := "intl"
	globalKeySet := false
	authReq := false
	if snap != nil {
		if snap.DefaultRealm == "cn" || snap.DefaultRealm == "intl" {
			realm = snap.DefaultRealm
		}
		globalKeySet = snap.EnvAPIKey != ""
		authReq = snap.AuthRequired()
	}

	var models []map[string]any
	if m.catalog != nil {
		models = m.catalog.ModelsForRealm(realm)
	}
	if models == nil {
		models = []map[string]any{}
	}

	selected, configured := m.loadAgentModelSelection()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                 true,
		"clients":                 detectLocalAgentClients(),
		"models":                  models,
		"selected_models":         selected,
		"models_configured":       configured,
		"model_embedding_clients": append([]string(nil), modelEmbeddingClients...),
		"keys":                    keys,
		"global_key_set":          globalKeySet,
		"auth_required":           authReq,
		"gateway":                 map[string]any{"base_url": m.baseURLHint(r)},
	})
}

// HandleAgentsCLI serves GET /agents/cli (returns wb_agents.py when present or a clean helper notice).
func (m *MiscHandler) HandleAgentsCLI(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	candidates := []string{
		filepath.Join(m.repoDir, "wb_agents.py"),
		filepath.Join(filepath.Dir(m.repoDir), "wb_agents.py"),
	}
	for _, path := range candidates {
		if body, err := os.ReadFile(path); err == nil && len(body) > 0 {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", `inline; filename="wb_agents.py"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}
	msg := "# wb-gateway-go: configure your client manually with base_url=" + m.baseURLHint(r) + "\n"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(msg))
}

// HandleAgentsModelSelection serves GET /agents/model-selection and POST /agents/model-selection.
func (m *MiscHandler) HandleAgentsModelSelection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "", http.MethodGet:
		selected, configured := m.loadAgentModelSelection()
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":      configured,
			"selected_models": selected,
		})
	case http.MethodPost:
		payload, err := readJSONObjectBody(r, 512*1024)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
			return
		}
		rawModels, exists := payload["models"]
		if !exists || rawModels == nil {
			writeError(w, http.StatusBadRequest, "models is required", "invalid_request_error")
			return
		}
		list, ok := rawModels.([]any)
		if !ok {
			writeError(w, http.StatusBadRequest, "models must be a list", "invalid_request_error")
			return
		}
		selected, saveErr := m.saveAgentModelSelection(list)
		if saveErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save model selection: %v", saveErr), "server_error")
			return
		}
		m.logf("INFO", "agents", "agents model selection saved: %d model(s)", len(selected))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"configured":      true,
			"selected_models": selected,
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
	}
}

// HandleAgentsApply serves POST /agents/apply.
func (m *MiscHandler) HandleAgentsApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if !m.agentsClientAllowed(r) {
		writeError(w, http.StatusForbidden, "agent config is only available from the machine running the gateway", "invalid_request_error")
		return
	}
	payload, err := readJSONObjectBody(r, 512*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	clientID := firstNonEmpty(asString(payload["client"]), asString(payload["client_id"]))
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "client is required", "invalid_request_error")
		return
	}
	baseURL := strings.TrimSpace(asString(payload["base_url"]))
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		writeError(w, http.StatusBadRequest, "base_url must start with http:// or https://", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       false,
		"client":   clientID,
		"label":    clientID,
		"base_url": baseURL,
		"model":    strings.TrimSpace(asString(payload["model"])),
		"files":    []string{},
		"warnings": []string{"Automatic local CLI config patching is disabled in Go server/container mode; copy the base URL and API key manually."},
	})
}

// HandleAgentsRestore serves POST /agents/restore.
func (m *MiscHandler) HandleAgentsRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if !m.agentsClientAllowed(r) {
		writeError(w, http.StatusForbidden, "agent config is only available from the machine running the gateway", "invalid_request_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	clientID := firstNonEmpty(asString(payload["client"]), asString(payload["client_id"]))
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "client is required", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"client":   clientID,
		"label":    clientID,
		"restored": []string{},
		"deleted":  []string{},
		"message":  "no backups to restore in Go server/container mode",
	})
}

// --- /updates/* handlers ---

func (m *MiscHandler) updatesStatusPayload() map[string]any {
	return map[string]any{
		"current_version":  m.version,
		"latest_version":   m.version,
		"update_available": false,
		"repository":       "",
		"enabled":          false,
		"checking":         false,
		"last_attempt":     nil,
		"last_success":     nil,
		"last_error":       "",
		"release_url":      "",
		"latest_tag":       "",
		"published_at":     "",
		"install_enabled":  false,
		"installation": map[string]any{
			"state":   "unavailable",
			"message": "Go binary deployment manages upgrades externally",
		},
		"msg": "当前运行 Go 网关版本 " + m.version,
	}
}

// HandleGetUpdates serves GET /updates.
func (m *MiscHandler) HandleGetUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, m.updatesStatusPayload())
}

// HandleGetUpdateBackups serves GET /updates/backups.
func (m *MiscHandler) HandleGetUpdateBackups(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	raw, _ := readJSONMapFile(m.settingsPath())
	writeJSON(w, http.StatusOK, map[string]any{
		"source":           "wb-gateway-go",
		"backups":          []any{},
		"current_version":  m.version,
		"keep_backups":     extractKeepBackups(raw),
		"keep_backups_max": maxKeepBackups,
		"rollback_enabled": false,
		"msg":              "Go 二进制模式不维护应用层备份",
	})
}

// HandleCheckUpdates serves POST /updates/check.
func (m *MiscHandler) HandleCheckUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	payload := m.updatesStatusPayload()
	payload["ok"] = true
	writeJSON(w, http.StatusOK, payload)
}

// HandleInstallUpdate serves POST /updates/install.
func (m *MiscHandler) HandleInstallUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"ok":  false,
		"msg": "Go 网关暂不支持面板内自动覆盖安装，请替换二进制或重建容器",
	})
}

// HandleRollbackUpdate serves POST /updates/rollback.
func (m *MiscHandler) HandleRollbackUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"ok":  false,
		"msg": "Go 网关不支持面板内回退，无可用备份",
	})
}

// --- /console/* handlers ---

// HandleConsoleState serves GET /console/state.
func (m *MiscHandler) HandleConsoleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"mode":      "web",
		"visible":   false,
	})
}

// HandleConsoleToggle serves POST /console/toggle.
func (m *MiscHandler) HandleConsoleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"mode":    "web",
		"url":     "/dashboard?tab=logs",
		"visible": false,
	})
}

// --- /codearts/* disabled stubs ---

// HandleCodeartsStub serves GET/POST /codearts/* with clean disabled JSON responses
// so dashboard.html never raises console or toast errors when inspecting CodeArts views.
func (m *MiscHandler) HandleCodeartsStub(w http.ResponseWriter, r *http.Request) {
	path := ""
	if r != nil && r.URL != nil {
		path = r.URL.Path
	}
	if path == "/codearts/overview" {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
			"enabled":    false,
			"accounts":   []any{},
			"models":     []any{},
			"stats": map[string]any{
				"total":    0,
				"healthy":  0,
				"cooling":  0,
				"disabled": 0,
				"credits":  nil,
			},
			"message": "CodeArts disabled in Go build",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         false,
		"configured": false,
		"accounts":   []any{},
		"message":    "CodeArts disabled in Go build",
	})
}
