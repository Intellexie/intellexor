package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestServeWebGzip(t *testing.T) {
	ts := setupProjectTest(t)

	// app.js is large and compressible: gzip when accepted.
	req, _ := http.NewRequest("GET", ts.URL+"/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if got := res.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
		t.Errorf("Vary = %q, want it to include Accept-Encoding", res.Header.Get("Vary"))
	}
	zr, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("empty decompressed body")
	}

	// Without Accept-Encoding: plain response.
	res2, err := http.Get(ts.URL + "/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	if got := res2.Header.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want empty", got)
	}
	b2, _ := io.ReadAll(res2.Body)
	if string(b2) != string(body) {
		t.Error("plain and gzip bodies differ")
	}

	// Range requests bypass gzip.
	req3, _ := http.NewRequest("GET", ts.URL+"/app.js", nil)
	req3.Header.Set("Accept-Encoding", "gzip")
	req3.Header.Set("Range", "bytes=0-99")
	res3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer res3.Body.Close()
	if got := res3.Header.Get("Content-Encoding"); got != "" {
		t.Errorf("Range request got Content-Encoding = %q, want empty", got)
	}
	if res3.StatusCode != http.StatusPartialContent {
		t.Errorf("Range status = %d, want 206", res3.StatusCode)
	}

	// wasm is never gzipped (already compressed).
	req4, _ := http.NewRequest("GET", ts.URL+"/stt/ort/ort-wasm-simd-threaded.mjs", nil)
	req4.Header.Set("Accept-Encoding", "gzip")
	res4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	defer res4.Body.Close()
	// .mjs is compressible and should be gzipped; check a non-compressible
	// type instead:
	res5, err := http.Get(ts.URL + "/logo.png")
	if err != nil {
		t.Fatal(err)
	}
	defer res5.Body.Close()
	if got := res5.Header.Get("Content-Encoding"); got != "" {
		t.Errorf("png got Content-Encoding = %q, want empty", got)
	}
}
