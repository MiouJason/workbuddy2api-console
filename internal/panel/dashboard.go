package panel

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const (
	uiLanguagePlaceholder = "__WB_UI_LANGUAGE__"
	defaultUILanguage     = "zh"
)

func normalizeUILanguage(lang string) string {
	switch strings.TrimSpace(lang) {
	case "zh", "zh-Hant", "en":
		return strings.TrimSpace(lang)
	default:
		return defaultUILanguage
	}
}

// ifNoneMatchHit evaluates RFC 7232 §3.2 weak comparison for If-None-Match
// against a strong ETag, matching wb_proxy._if_none_match_hit.
func ifNoneMatchHit(headerValue, etag string) bool {
	if headerValue == "" || etag == "" {
		return false
	}
	for _, token := range strings.Split(headerValue, ",") {
		token = strings.TrimSpace(token)
		if token == "*" {
			return true
		}
		if strings.HasPrefix(token, "W/") {
			token = strings.TrimSpace(token[2:])
		}
		if token != "" && token == etag {
			return true
		}
	}
	return false
}

// ServeDashboard serves dashboard.html directly from disk on every request (hot-reload),
// substitutes __WB_UI_LANGUAGE__ with the active UI language (zh, zh-Hant, en), builds a
// strong ETag from (mtimeNano, size, lang), and answers 304 Not Modified on matching
// If-None-Match without transferring the HTML body.
func ServeDashboard(dashboardPath string, getLang func() string) http.HandlerFunc {
	placeholder := []byte(uiLanguagePlaceholder)
	return func(w http.ResponseWriter, r *http.Request) {
		lang := defaultUILanguage
		if getLang != nil {
			lang = normalizeUILanguage(getLang())
		}

		f, err := os.Open(dashboardPath)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("dashboard.html unavailable: %v", err), "server_error")
			return
		}
		defer f.Close()

		var etag string
		if info, statErr := f.Stat(); statErr == nil {
			etag = fmt.Sprintf(`"%x-%x-%s"`, info.ModTime().UnixNano(), info.Size(), lang)
		}

		if etag != "" && ifNoneMatchHit(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}

		body, err := io.ReadAll(f)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("dashboard.html unavailable: %v", err), "server_error")
			return
		}

		body = bytes.ReplaceAll(body, placeholder, []byte(lang))

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Cache-Control", "no-cache")
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}
}
