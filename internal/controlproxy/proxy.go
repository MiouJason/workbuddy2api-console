package controlproxy

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// New returns an httputil.ReverseProxy that transparently forwards control-plane
// requests (dashboard, OAuth, accounts, settings, SSE /logs, media, analytics)
// to targetURL (for example "http://127.0.0.1:17863").
func New(targetURL string) (*httputil.ReverseProxy, error) {
	raw := strings.TrimSpace(targetURL)
	if raw == "" {
		return nil, fmt.Errorf("controlproxy: target URL is empty")
	}
	target, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("controlproxy: invalid target URL %q: %w", raw, err)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("controlproxy: target URL must have http/https scheme and host, got %q", raw)
	}

	transport := &http.Transport{
		Proxy: nil, // Always connect directly to the local Python control plane.
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true, // Pass ETag, gzip, and dashboard HTML through untouched.
	}

	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // Immediate flush for SSE streams such as /logs.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			if prior := pr.In.Header["X-Forwarded-For"]; len(prior) > 0 {
				pr.Out.Header["X-Forwarded-For"] = append([]string(nil), prior...)
			}
			pr.SetXForwarded()

			// Preserve the client's original Host header for dashboard/OAuth links.
			if pr.In.Host != "" {
				pr.Out.Host = pr.In.Host
			}

			// Preserve upstream X-Forwarded-Proto when sitting behind TLS termination.
			if proto := strings.TrimSpace(pr.In.Header.Get("X-Forwarded-Proto")); proto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}

			// Set X-Real-IP (preserving any prior value from an outer proxy).
			clientIP := extractClientIP(pr.In.RemoteAddr)
			if priorRealIP := strings.TrimSpace(pr.In.Header.Get("X-Real-IP")); priorRealIP != "" {
				pr.Out.Header.Set("X-Real-IP", priorRealIP)
			} else if clientIP != "" {
				pr.Out.Header.Set("X-Real-IP", clientIP)
			}

			// Fallback X-Forwarded-For when RemoteAddr lacked a port (SetXForwarded skips it).
			if pr.Out.Header.Get("X-Forwarded-For") == "" && clientIP != "" {
				if prior := pr.In.Header.Values("X-Forwarded-For"); len(prior) > 0 {
					pr.Out.Header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+clientIP)
				} else {
					pr.Out.Header.Set("X-Forwarded-For", clientIP)
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": "control plane unreachable: " + err.Error(),
					"type":    "control_plane_error",
					"code":    http.StatusBadGateway,
				},
			})
		},
	}

	return proxy, nil
}

func extractClientIP(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if remoteAddr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		return host
	}
	return remoteAddr
}
