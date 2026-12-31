package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// staticFS is the embedded web UI (vanilla HTML/JS/CSS, zero npm deps —
// DECISIONS D5). It ships inside the xcut binary: `xcut serve` is the whole
// product.
//
//go:embed all:static
var staticFS embed.FS

// staticAsset is one embedded UI file with everything a response needs
// precomputed once at boot: the raw bytes, a gzip body when the type is worth
// compressing, the content type and a content-hash ETag. The UI is ~150 KB of
// text shipped inside the binary; serving it per request with a fresh encode
// would put gzip in the hot path, while computing it once costs a few ms and
// nothing per request.
type staticAsset struct {
	// body and gzipped do not share an ETag: an ETag names one
	// representation, and Vary: Accept-Encoding is what keeps a cache from
	// mixing the two.
	body        []byte
	gzipped     []byte
	contentType string
	etag        string
	etagGzip    string
}

// registerStatic mounts the embedded UI at "/". API routes take precedence
// because they are registered with more specific patterns.
//
// Responses carry a content-hash ETag and Cache-Control: no-cache: the binary
// changes the bytes, the bytes change the ETag, and a reload revalidates to a
// bodiless 304 instead of re-downloading ~150 KB. Accept-Encoding: gzip gets
// the precompressed body (the four text assets shrink to ~31% of their size).
// X-Content-Type-Options: nosniff keeps a browser from re-reading a JS/CSS
// asset as something else.
func registerStatic(mux *http.ServeMux) {
	handler, err := newStaticHandler()
	if err != nil {
		panic("api: embedded static FS broken: " + err.Error())
	}
	mux.Handle("GET /", handler)
}

// newStaticHandler builds the UI handler over the embedded files.
func newStaticHandler() (http.Handler, error) {
	assets, err := loadStaticAssets()
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		a, ok := assets[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.Set("Cache-Control", "no-cache")
		h.Set("Vary", "Accept-Encoding")

		useGzip := a.gzipped != nil && acceptsGzip(r.Header.Get("Accept-Encoding"))
		body, etag := a.body, a.etag
		if useGzip {
			body, etag = a.gzipped, a.etagGzip
		}
		h.Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		h.Set("Content-Type", a.contentType)
		h.Set("Content-Length", strconv.Itoa(len(body)))
		if useGzip {
			h.Set("Content-Encoding", "gzip")
		}
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}), nil
}

// loadStaticAssets reads every embedded file once and precomputes its
// representations. Names are slash-separated relative paths, the same strings
// a request path resolves to.
func loadStaticAssets() (map[string]*staticAsset, error) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	assets := map[string]*staticAsset{}
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		raw, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		ct := staticContentType(p)
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:16])
		a := &staticAsset{
			body:        raw,
			contentType: ct,
			etag:        `"` + hash + `"`,
		}
		if staticCompressible(ct) {
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			if _, err := zw.Write(raw); err != nil {
				return err
			}
			if err := zw.Close(); err != nil {
				return err
			}
			// Keep the compressed body only when it actually pays for itself;
			// a tiny or incompressible file is cheaper raw.
			if buf.Len() < len(raw) {
				a.gzipped = buf.Bytes()
				a.etagGzip = `"` + hash + `-gzip"`
			}
		}
		assets[p] = a
		return nil
	})
	if err != nil {
		return nil, err
	}
	return assets, nil
}

// staticContentType maps the UI's extensions explicitly instead of trusting
// the platform MIME table: on Windows mime.TypeByExtension consults the
// registry, so two machines could label the same script differently, and a
// strict MIME check (nosniff) turns that difference into a broken page.
func staticContentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// staticCompressible: the UI's text assets. Already-compressed formats
// (png, ico) are left alone — gzip would only add bytes and CPU.
func staticCompressible(ct string) bool {
	return strings.HasPrefix(ct, "text/") ||
		ct == "application/json" ||
		ct == "image/svg+xml"
}

// acceptsGzip parses an Accept-Encoding header: a gzip token whose q-value is
// not zero (gzip;q=0 is an explicit refusal).
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		q := 1.0
		for _, param := range fields[1:] {
			param = strings.TrimSpace(param)
			if strings.HasPrefix(strings.ToLower(param), "q=") {
				if v, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
					q = v
				}
			}
		}
		return q > 0
	}
	return false
}

// etagMatches implements If-None-Match against one strong ETag: a comma-
// separated list, "*", and weak validators (W/ prefix) compare by value.
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(header, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" {
			return true
		}
		if strings.TrimPrefix(c, "W/") == want {
			return true
		}
	}
	return false
}
