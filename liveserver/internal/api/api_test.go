package api

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"llhlslab/liveserver/internal/experiment"
)

type fakeExp struct {
	mu       sync.Mutex
	enabled  bool
	calls    int
	keyframe *int
	err      error
}

func (f *fakeExp) Status() experiment.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return experiment.Status{Enabled: f.enabled, State: experiment.StateStopped}
}

func (f *fakeExp) SetEnabled(e bool, keyframe *int) (experiment.Status, bool, error) {
	f.mu.Lock()
	f.calls++
	f.keyframe = keyframe
	if f.err != nil {
		err := f.err
		f.mu.Unlock()
		return f.Status(), false, err
	}
	changed := f.enabled != e
	f.enabled = e
	f.mu.Unlock()
	return f.Status(), changed, nil
}

var (
	jpegA = []byte{0xFF, 0xD8, 'A', 0xFF, 0xD9}
	jpegP = []byte{0xFF, 0xD8, 'P', 0xFF, 0xD9}
)

func setup(t *testing.T) (*httptest.Server, *fakeExp, string) {
	t.Helper()
	dir := t.TempDir()
	web := filepath.Join(dir, "web")
	_ = os.MkdirAll(filepath.Join(web, "static"), 0o755)
	_ = os.WriteFile(filepath.Join(web, "index.html"), []byte("<!doctype html>index"), 0o644)
	_ = os.WriteFile(filepath.Join(web, "static", "app.js"), []byte("// app"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "placeholder.jpg"), jpegP, 0o644)
	exp := &fakeExp{}
	hls := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hls:"+r.URL.Path) })
	h := NewHandler(Options{
		WebDir:          web,
		SnapshotPath:    filepath.Join(dir, "live.jpg"),
		PlaceholderPath: filepath.Join(dir, "placeholder.jpg"),
		Experiment:      exp,
		HLS:             hls,
		Logger:          log.New(io.Discard, "", 0),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, exp, dir
}

func do(t *testing.T, method, url, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

var jsonHdr = map[string]string{"Content-Type": "application/json"}

func TestPutExperiment(t *testing.T) {
	srv, exp, _ := setup(t)
	u := srv.URL + "/api/experiment"

	resp, body := do(t, "PUT", u, `{"enabled": true}`, jsonHdr)
	if resp.StatusCode != http.StatusAccepted || !strings.Contains(body, `"enabled": true`) {
		t.Fatalf("ON: %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("headers: %v", resp.Header)
	}
	resp, _ = do(t, "PUT", u, `{"enabled": true}`, jsonHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeated ON should be 200 (no change): %d", resp.StatusCode)
	}

	bad := map[string]string{
		`not json`:                        "invalid JSON",
		`{"enabled": "yes"}`:              "invalid JSON",
		`{"enabled": true, "cmd": "rm"}`:  "unknown field",
		`{}`:                              "required",
		`{"enabled": true}{"enabled": 1}`: "trailing",
		`{"enabled": null}`:               "required",
		`[true]`:                          "invalid JSON",
		`{"enabled": true, "keyframeIntervalSec": 1.5}`: "invalid JSON",
		`{"enabled": true, "keyframeIntervalSec": "5"}`: "invalid JSON",
	}
	before := exp.calls
	for b, want := range bad {
		resp, body := do(t, "PUT", u, b, jsonHdr)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", b, resp.StatusCode, body)
		}
	}
	resp, _ = do(t, "PUT", u, `{"enabled": false}`, map[string]string{"Content-Type": "text/plain"})
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: %d", resp.StatusCode)
	}
	resp, _ = do(t, "PUT", u, `{"enabled": false, "pad": "`+strings.Repeat("x", 2000)+`"}`, jsonHdr)
	if resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusBadRequest {
		t.Errorf("large body: %d", resp.StatusCode)
	}
	if exp.calls != before {
		t.Fatalf("invalid requests reached the manager")
	}
}

func TestCrossOriginPutRejected(t *testing.T) {
	srv, exp, _ := setup(t)
	u := srv.URL + "/api/experiment"
	cases := []map[string]string{
		{"Content-Type": "application/json", "Origin": "http://evil.example"},
		{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"},
		{"Content-Type": "application/json", "Sec-Fetch-Site": "same-site"},
	}
	for _, h := range cases {
		resp, _ := do(t, "PUT", u, `{"enabled": true}`, h)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%v: %d", h, resp.StatusCode)
		}
	}
	if exp.calls != 0 {
		t.Fatal("cross-origin request reached the manager")
	}
	// 同一オリジン（ブラウザが付ける Sec-Fetch-Site: same-origin）は許可
	resp, _ := do(t, "PUT", u, `{"enabled": true}`, map[string]string{
		"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Origin": srv.URL})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("same-origin: %d", resp.StatusCode)
	}
	// プリフライトに CORS で応答しない
	resp, _ = do(t, "OPTIONS", u, "", map[string]string{"Origin": "http://evil.example", "Access-Control-Request-Method": "PUT"})
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("OPTIONS: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestRoutingAndMethods(t *testing.T) {
	srv, _, _ := setup(t)
	cases := []struct {
		method, path string
		code         int
		contains     string
	}{
		{"GET", "/", 200, "index"},
		{"POST", "/", 405, ""},
		{"GET", "/index.html", 404, ""},
		{"GET", "/static/app.js", 200, "// app"},
		{"GET", "/static/", 404, ""},
		{"GET", "/static/../index.html", 307, ""}, // ServeMux が正規化パス /index.html へ誘導（その先は 404）
		{"GET", "/healthz", 200, "ok"},
		{"GET", "/api/experiment", 200, `"state": "stopped"`},
		{"DELETE", "/api/experiment", 405, ""},
		{"POST", "/api/experiment", 405, ""},
		{"GET", "/api/other", 404, ""},
		{"GET", "/nope", 404, ""},
		{"POST", "/live.jpg", 405, ""},
		{"GET", "/hls/test/index.m3u8", 200, "hls:/hls/test/index.m3u8"},
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.code || !strings.Contains(string(b), c.contains) {
			t.Errorf("%s %s: %d %q", c.method, c.path, resp.StatusCode, b)
		}
	}
}

func TestSnapshotServing(t *testing.T) {
	srv, _, dir := setup(t)
	get := func() (*http.Response, []byte) {
		resp, err := http.Get(srv.URL + "/live.jpg")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}
	// 1. まだ live.jpg が無い → 待機用 JPEG
	resp, b := get()
	if resp.StatusCode != 200 || string(b) != string(jpegP) || resp.Header.Get("X-Snapshot-Source") != "placeholder" {
		t.Fatalf("placeholder: %d %q %v", resp.StatusCode, b, resp.Header)
	}
	if resp.Header.Get("Content-Type") != "image/jpeg" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %v", resp.Header)
	}
	// 2. live.jpg がある → それを返し、mtime を提示
	live := filepath.Join(dir, "live.jpg")
	_ = os.WriteFile(live, jpegA, 0o644)
	mt := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	_ = os.Chtimes(live, mt, mt)
	resp, b = get()
	if string(b) != string(jpegA) || resp.Header.Get("X-Snapshot-Source") != "live" {
		t.Fatalf("live: %q %v", b, resp.Header)
	}
	if got, _ := time.Parse(time.RFC3339Nano, resp.Header.Get("X-Snapshot-Updated-At")); !got.Equal(mt) {
		t.Fatalf("updated-at = %q", resp.Header.Get("X-Snapshot-Updated-At"))
	}
	// 3. 不完全な JPEG は配信しない
	_ = os.WriteFile(live, []byte{0xFF, 0xD8, 'x'}, 0o644)
	resp, _ = get()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("truncated JPEG served: %d", resp.StatusCode)
	}
}

func TestStatusJSONShape(t *testing.T) {
	srv, _, _ := setup(t)
	resp, body := do(t, "GET", srv.URL+"/api/experiment", "", nil)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"enabled", "state", "generation", "publisherRunning", "snapshotRunning", "hlsReady", "snapshotUpdatedAt", "error"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing key %q in %s", k, body)
		}
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("status must not be cached")
	}
}

func TestPutExperimentKeyframe(t *testing.T) {
	srv, exp, _ := setup(t)
	u := srv.URL + "/api/experiment"

	resp, body := do(t, "PUT", u, `{"enabled": true, "keyframeIntervalSec": 5}`, jsonHdr)
	if resp.StatusCode != http.StatusAccepted || exp.keyframe == nil || *exp.keyframe != 5 {
		t.Fatalf("ON with keyframe: %d %s (keyframe %v)", resp.StatusCode, body, exp.keyframe)
	}
	resp, _ = do(t, "PUT", u, `{"enabled": false}`, jsonHdr)
	if resp.StatusCode != http.StatusAccepted || exp.keyframe != nil {
		t.Fatalf("OFF without keyframe should pass nil: %d %v", resp.StatusCode, exp.keyframe)
	}
	for err, code := range map[error]int{
		experiment.ErrKeyframeOutOfRange: http.StatusBadRequest,
		experiment.ErrKeyframeConflict:   http.StatusConflict,
	} {
		exp.err = err
		resp, body := do(t, "PUT", u, `{"enabled": true, "keyframeIntervalSec": 99}`, jsonHdr)
		if resp.StatusCode != code || !strings.Contains(body, "keyframe") {
			t.Errorf("%v: %d %s", err, resp.StatusCode, body)
		}
	}
}
