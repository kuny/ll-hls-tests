package proxy

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type recorded struct {
	method, path, rawQuery, rng, acceptEnc, cookie, host string
}

func newUpstream(t *testing.T, h http.HandlerFunc) (*httptest.Server, chan recorded) {
	t.Helper()
	ch := make(chan recorded, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch <- recorded{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Range"),
			r.Header.Get("Accept-Encoding"), r.Header.Get("Cookie"), r.Host}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func newProxy(t *testing.T, upstream string, ready *atomic.Bool, timeout time.Duration) http.Handler {
	u, _ := url.Parse(upstream)
	return New(Options{
		Upstream: u, Prefix: "/hls", StreamPath: "test",
		Ready:   ready.Load,
		Timeout: timeout,
		Logger:  log.New(io.Discard, "", 0),
	})
}

func readyTrue() *atomic.Bool { b := &atomic.Bool{}; b.Store(true); return b }

func TestForwardsPathQueryAndRange(t *testing.T) {
	up, ch := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Set-Cookie", "cookieCheck=1; HttpOnly; Secure; SameSite=None")
		w.Header().Set("Cache-Control", "max-age=30")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = io.WriteString(w, "#EXTM3U\n")
	})
	h := newProxy(t, up.URL, readyTrue(), 5*time.Second)
	front := httptest.NewServer(h)
	defer front.Close()

	req, _ := http.NewRequest("GET", front.URL+"/hls/test/video1_stream.m3u8?_HLS_msn=12&_HLS_part=3&_HLS_skip=YES", nil)
	req.Header.Set("Range", "bytes=0-99")
	req.Header.Set("Cookie", "secret=1")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	got := <-ch
	if got.path != "/test/video1_stream.m3u8" {
		t.Errorf("upstream path = %q (prefix must be stripped)", got.path)
	}
	if got.rawQuery != "_HLS_msn=12&_HLS_part=3&_HLS_skip=YES" {
		t.Errorf("upstream query = %q", got.rawQuery)
	}
	if got.rng != "bytes=0-99" {
		t.Errorf("Range not forwarded: %q", got.rng)
	}
	if got.cookie != "" || got.acceptEnc != "" {
		t.Errorf("cookie/accept-encoding must not be forwarded: %+v", got)
	}
	if got.host != strings.TrimPrefix(up.URL, "http://") {
		t.Errorf("upstream Host = %q", got.host)
	}
	if resp.StatusCode != http.StatusPartialContent || string(body) != "#EXTM3U\n" {
		t.Errorf("response = %d %q", resp.StatusCode, body)
	}
	if v := resp.Header.Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("CORS header leaked: %q", v)
	}
	if v := resp.Header.Get("Set-Cookie"); v != "" {
		t.Errorf("Set-Cookie leaked: %q", v)
	}
	if v := resp.Header.Get("Cache-Control"); v != "no-store" {
		t.Errorf("Cache-Control = %q", v)
	}
	if v := resp.Header.Get("Content-Type"); v != "application/vnd.apple.mpegurl" {
		t.Errorf("Content-Type = %q", v)
	}
}

func TestHeadIsForwarded(t *testing.T) {
	up, ch := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 5*time.Second))
	defer front.Close()
	resp, err := http.Head(front.URL + "/hls/test/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := <-ch; got.method != "HEAD" || resp.StatusCode != 200 {
		t.Fatalf("HEAD: upstream %+v, status %d", got, resp.StatusCode)
	}
}

func TestRejectsWhenNotReady(t *testing.T) {
	up, ch := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {})
	ready := &atomic.Bool{}
	front := httptest.NewServer(newProxy(t, up.URL, ready, 5*time.Second))
	defer front.Close()
	resp, err := http.Get(front.URL + "/hls/test/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("status = %d, cache = %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	select {
	case r := <-ch:
		t.Fatalf("upstream contacted while not ready: %+v", r)
	default:
	}
}

func TestRejectsInvalidPathsAndMethods(t *testing.T) {
	up, ch := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 5*time.Second))
	defer front.Close()

	cases := map[string]int{
		"/hls/test/":                     404,
		"/hls/test/../../etc/passwd":     404, // クライアント側で正規化されても /etc/passwd になり範囲外
		"/hls/test/%2e%2e/secret":        404,
		"/hls/test/a%2Fb.m3u8":           404,
		"/hls/other/index.m3u8":          404,
		"/hls/test/sub/dir.m3u8":         404,
		"/hls/test/.hidden":              404,
		"/hls/http://evil.example/x":     404,
		"/hls/test/index.m3u8?x=1":       200,
		"/hls/test/abc_part12.mp4":       200,
		"/hls/test/abc-init_1.mp4?y=foo": 200,
	}
	for p, want := range cases {
		req, _ := http.NewRequest("GET", front.URL+p, nil)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", p, resp.StatusCode, want)
		}
	}
	for i := 0; i < 3; i++ {
		<-ch // 200 の 3 件のみ上流へ
	}
	select {
	case r := <-ch:
		t.Fatalf("unexpected upstream request %+v", r)
	default:
	}

	for _, m := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
		req, _ := http.NewRequest(m, front.URL+"/hls/test/index.m3u8", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d", m, resp.StatusCode)
		}
	}
}

func TestLocationRewrite(t *testing.T) {
	var upURL string
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/a.m3u8":
			w.Header().Set("Location", "/test/index.m3u8")
		case "/test/b.m3u8":
			w.Header().Set("Location", upURL+"/test/index.m3u8?x=1")
		case "/test/c.m3u8":
			w.Header().Set("Location", "http://evil.example/")
		}
		w.WriteHeader(http.StatusFound)
	})
	upURL = up.URL
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 5*time.Second))
	defer front.Close()
	want := map[string]string{
		"a.m3u8": "/hls/test/index.m3u8",
		"b.m3u8": "/hls/test/index.m3u8?x=1",
		"c.m3u8": "",
	}
	for f, w := range want {
		req, _ := http.NewRequest("GET", front.URL+"/hls/test/"+f, nil)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Location"); got != w {
			t.Errorf("%s: Location = %q, want %q", f, got, w)
		}
	}
}

// LL-HLS のブロッキングリロードはタイムアウトより短ければ打ち切られない。
func TestBlockingRequestNotCutShort(t *testing.T) {
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		_, _ = io.WriteString(w, "#EXTM3U\n")
	})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 5*time.Second))
	defer front.Close()
	resp, err := http.Get(front.URL + "/hls/test/v.m3u8?_HLS_msn=5&_HLS_part=0")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "#EXTM3U\n" {
		t.Fatalf("blocking request: %d %q", resp.StatusCode, b)
	}
}

// 上限を超えた要求は 504 で打ち切られる（無制限にはしない）。
func TestUpperTimeout(t *testing.T) {
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 200*time.Millisecond))
	defer front.Close()
	start := time.Now()
	resp, err := http.Get(front.URL + "/hls/test/v.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout || time.Since(start) > 2*time.Second {
		t.Fatalf("status %d after %s", resp.StatusCode, time.Since(start))
	}
}

// クライアントの中断が上流へ伝播する。
func TestClientCancelPropagates(t *testing.T) {
	upCanceled := make(chan struct{})
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(upCanceled)
		case <-time.After(5 * time.Second):
		}
	})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 10*time.Second))
	defer front.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", front.URL+"/hls/test/v.m3u8?_HLS_msn=99", nil)
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	_, err := http.DefaultClient.Do(req)
	if err == nil {
		t.Fatal("expected client error after cancel")
	}
	select {
	case <-upCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
}

// ストリーミング中の本体はバッファされずに順次届く。
func TestStreamsWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	up, _ := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "second")
	})
	front := httptest.NewServer(newProxy(t, up.URL, readyTrue(), 5*time.Second))
	defer front.Close()
	resp, err := http.Get(front.URL + "/hls/test/p.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 5)
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(resp.Body, buf); done <- err }()
	select {
	case err := <-done:
		if err != nil || string(buf) != "first" {
			t.Fatalf("read %q %v", buf, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first chunk was buffered")
	}
	close(release)
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "second" {
		t.Fatalf("rest = %q", rest)
	}
}
