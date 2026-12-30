package web

import (
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

// gzipMin is the smallest answer worth compressing.
const gzipMin = 1024

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q, isQ := strings.CutPrefix(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=")
		v, err := strconv.ParseFloat(q, 64)
		return !isQ || err != nil || v > 0
	}
	return false
}

// compressed gzips text answers (JSON, scripts, styles, pages) for clients that take it. A transcript
// is JSON full of repeated keys and prose, and shrinks several times over.
func compressed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzipWriter{ResponseWriter: w, status: http.StatusOK}
		defer g.close()
		next.ServeHTTP(g, r)
	})
}

// gzipWriter decides at the first write, when the content type is known, whether to compress.
type gzipWriter struct {
	http.ResponseWriter
	status  int
	started bool
	gz      *gzip.Writer
}

func (g *gzipWriter) WriteHeader(status int) {
	if !g.started {
		g.status = status
	}
}

func (g *gzipWriter) start(first []byte) {
	g.started = true
	h := g.Header()
	if g.status == http.StatusOK && len(first) >= gzipMin && h.Get("Content-Encoding") == "" && compressible(h.Get("Content-Type")) {
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		h.Set("Content-Encoding", "gzip")
		g.gz = gzip.NewWriter(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(g.status)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.started {
		g.start(b)
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

func (g *gzipWriter) close() {
	if !g.started {
		g.start(nil)
	}
	if g.gz != nil {
		_ = g.gz.Close()
	}
}

func compressible(contentType string) bool {
	t, _, _ := strings.Cut(contentType, ";")
	t = strings.TrimSpace(t)
	return strings.HasPrefix(t, "text/") || strings.HasSuffix(t, "json") || strings.HasSuffix(t, "javascript") || t == "image/svg+xml"
}
