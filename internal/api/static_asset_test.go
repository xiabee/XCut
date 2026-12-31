package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStaticAssetsCarryETagGzipAndRevalidation pins the static-UI contract:
// every text asset is served with a content ETag and revalidation headers, a
// gzip body when the client asks for one, and a 304 with no body when the
// validator matches. The pieces are checked together because they only pay off
// together — an ETag without a body-less 304 re-downloads, gzip without Vary
// lets a cache hand compressed bytes to a client that did not ask, and one
// ETag across two representations breaks both.
func TestStaticAssetsCarryETagGzipAndRevalidation(t *testing.T) {
	h, err := newStaticHandler()
	if err != nil {
		t.Fatalf("newStaticHandler: %v", err)
	}
	get := func(method, target string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// "/" is the page, with its declared type and the defensive headers.
	rec := get("GET", "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if got, want := rec.Body.String(), staticFile(t, "static/index.html"); got != want {
		t.Errorf("GET / body differs from the embedded index.html (%d vs %d bytes)", len(got), len(want))
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("GET / Content-Type = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache (revalidate, do not serve stale)", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Errorf("Vary = %q, must name Accept-Encoding", got)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || len(etag) < 10 {
		t.Errorf("ETag = %q, want a quoted content hash", etag)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q on a request that did not accept gzip", got)
	}

	for _, name := range []string{"app.js", "i18n.js", "style.css", "index.html"} {
		raw := staticFile(t, "static/"+name)
		plain := get("GET", "/"+name, nil)
		if plain.Code != http.StatusOK || plain.Body.String() != raw {
			t.Fatalf("%s: plain GET = %d / %d bytes, want 200 / %d", name, plain.Code, plain.Body.Len(), len(raw))
		}
		gz := get("GET", "/"+name, map[string]string{"Accept-Encoding": "gzip, deflate, br"})
		if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: gzip GET = %d / %q", name, gz.Code, gz.Header().Get("Content-Encoding"))
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz.Body.Bytes()))
		if err != nil {
			t.Fatalf("%s: gzip body unreadable: %v", name, err)
		}
		unpacked, err := io.ReadAll(zr)
		if err != nil || string(unpacked) != raw {
			t.Fatalf("%s: gzip body does not round-trip to the raw asset (err=%v)", name, err)
		}
		if gz.Body.Len() >= plain.Body.Len() {
			t.Errorf("%s: gzip body %d bytes is not smaller than the raw %d — compression would only cost CPU", name, gz.Body.Len(), plain.Body.Len())
		}
		if gz.Header().Get("ETag") == plain.Header().Get("ETag") {
			t.Errorf("%s: gzip and identity share ETag %q — one validator cannot name two representations", name, gz.Header().Get("ETag"))
		}
		// Matching validator: 304, no body, same ETag echoed.
		again := get("GET", "/"+name, map[string]string{
			"Accept-Encoding": "gzip",
			"If-None-Match":   gz.Header().Get("ETag"),
		})
		if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Errorf("%s: conditional GET = %d / %d bytes, want 304 with no body", name, again.Code, again.Body.Len())
		}
		if again.Header().Get("ETag") != gz.Header().Get("ETag") {
			t.Errorf("%s: 304 ETag = %q, want %q", name, again.Header().Get("ETag"), gz.Header().Get("ETag"))
		}
		// A weak validator of the same value matches too.
		weak := get("GET", "/"+name, map[string]string{
			"Accept-Encoding": "gzip",
			"If-None-Match":   "W/" + gz.Header().Get("ETag"),
		})
		if weak.Code != http.StatusNotModified {
			t.Errorf("%s: weak validator GET = %d, want 304", name, weak.Code)
		}
		// The identity validator must NOT satisfy the gzip representation.
		cross := get("GET", "/"+name, map[string]string{
			"Accept-Encoding": "gzip",
			"If-None-Match":   plain.Header().Get("ETag"),
		})
		if cross.Code != http.StatusOK {
			t.Errorf("%s: identity validator answered %d for the gzip representation — representations got mixed", name, cross.Code)
		}
	}

	// An explicit refusal (q=0) keeps the identity body.
	refuse := get("GET", "/app.js", map[string]string{"Accept-Encoding": "gzip;q=0"})
	if got := refuse.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("gzip;q=0 got Content-Encoding %q, want identity", got)
	}

	// HEAD mirrors the GET headers without a body.
	head := get("HEAD", "/app.js", map[string]string{"Accept-Encoding": "gzip"})
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("HEAD /app.js = %d / %d bytes / %q", head.Code, head.Body.Len(), head.Header().Get("Content-Encoding"))
	}

	// Unknown names and traversal attempts are plain 404s: the lookup is a
	// map key, and the request path is cleaned before it becomes one.
	for _, p := range []string{"/does-not-exist.js", "/../go.mod", "/static/../static.go"} {
		if r := get("GET", p, nil); r.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, r.Code)
		}
	}
}

// TestStaticAssetHelpers: the Accept-Encoding and If-None-Match parsers are
// small but each edge is a real header shape browsers and proxies send.
func TestStaticAssetHelpers(t *testing.T) {
	for _, tc := range []struct {
		hdr  string
		want bool
	}{
		{"", false},
		{"gzip", true},
		{"gzip, deflate, br", true},
		{"deflate, gzip;q=0.8", true},
		{"gzip;q=0", false},
		{"gzip; q=0.000", false},
		{"br, deflate", false},
		{"x-gzip-not, gzip", true},
	} {
		if got := acceptsGzip(tc.hdr); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.hdr, got, tc.want)
		}
	}
	for _, tc := range []struct {
		hdr  string
		etag string
		want bool
	}{
		{"", `"abc"`, false},
		{`"abc"`, `"abc"`, true},
		{`"abc"`, `"def"`, false},
		{`"x", "abc"`, `"abc"`, true},
		{`W/"abc"`, `"abc"`, true},
		{`*`, `"abc"`, true},
	} {
		if got := etagMatches(tc.hdr, tc.etag); got != tc.want {
			t.Errorf("etagMatches(%q, %q) = %v, want %v", tc.hdr, tc.etag, got, tc.want)
		}
	}
}
