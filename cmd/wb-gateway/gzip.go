package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	skipGzip    bool
}

func (w *gzipResponseWriter) shouldSkipByHeader() bool {
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return true
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") ||
		strings.Contains(ct, "image/") ||
		strings.Contains(ct, "video/") ||
		strings.Contains(ct, "audio/") ||
		strings.Contains(ct, "application/zip") ||
		strings.Contains(ct, "application/gzip") {
		return true
	}
	return false
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if code == http.StatusNoContent || code == http.StatusNotModified || w.shouldSkipByHeader() {
		w.skipGzip = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.skipGzip {
		return w.ResponseWriter.Write(p)
	}
	return w.gz.Write(p)
}

func (w *gzipResponseWriter) Flush() {
	if !w.skipGzip && w.wroteHeader {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// withPanelGzip transparently gzip-compresses SPA static assets (/assets/*, /,
// /logo.svg) and panel JSON APIs while leaving AI streaming endpoints (/v1/*),
// SSE log streams (?stream=1), and binary media untouched.
func withPanelGzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		// Never wrap AI streaming/chat endpoints, SSE streams, or media downloads.
		if strings.HasPrefix(p, "/v1/") && p != "/v1/models" && p != "/v1/balance-summary" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Query().Get("stream") == "1" || strings.EqualFold(r.URL.Query().Get("stream"), "true") {
			next.ServeHTTP(w, r)
			return
		}

		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w)
		grw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		defer func() {
			if !grw.skipGzip && grw.wroteHeader {
				_ = gz.Close()
			}
			gz.Reset(io.Discard)
			gzipWriterPool.Put(gz)
		}()
		next.ServeHTTP(grw, r)
	})
}
