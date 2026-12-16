package experiment

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRTSP は DESCRIBE に固定ステータスで応答する。
func fakeRTSP(t *testing.T, status string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				line, _ := r.ReadString('\n')
				if !strings.HasPrefix(line, "DESCRIBE rtsp://") {
					return
				}
				for {
					l, err := r.ReadString('\n')
					if err != nil || l == "\r\n" {
						break
					}
				}
				_, _ = c.Write([]byte("RTSP/1.0 " + status + "\r\nCSeq: 1\r\n\r\n"))
			}(c)
		}
	}()
	return "rtsp://" + ln.Addr().String() + "/test"
}

func TestRTSPReady(t *testing.T) {
	ctx := context.Background()
	if err := (&LiveProbes{RTSPURL: fakeRTSP(t, "200 OK")}).RTSPReady(ctx); err != nil {
		t.Fatalf("200: %v", err)
	}
	if err := (&LiveProbes{RTSPURL: fakeRTSP(t, "404 Not Found")}).RTSPReady(ctx); !errors.Is(err, ErrNotPublished) {
		t.Fatalf("404: %v", err)
	}
	// MediaMTX 自体に接続できない場合は別のエラー
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	err := (&LiveProbes{RTSPURL: "rtsp://" + addr + "/test"}).RTSPReady(ctx)
	if err == nil || errors.Is(err, ErrNotPublished) || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("closed port: %v", err)
	}
}

func TestHLSReadyRequiresPart(t *testing.T) {
	withPart := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-STREAM-INF:BANDWIDTH=1000,CODECS=\"avc1.42c028\"\nvideo1_stream.m3u8\n"))
		case "/test/video1_stream.m3u8":
			body := "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-PART-INF:PART-TARGET=0.2\n#EXTINF:1.0,\nseg0.mp4\n"
			if withPart {
				body += "#EXT-X-PART:DURATION=0.2,URI=\"part0.mp4\"\n"
			}
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := &LiveProbes{HLSURL: srv.URL + "/test/index.m3u8"}
	if err := p.HLSReady(context.Background()); err != nil {
		t.Fatalf("with PART: %v", err)
	}
	withPart = false
	if err := p.HLSReady(context.Background()); err == nil {
		t.Fatal("playlist without PART must not be ready")
	}
	p404 := &LiveProbes{HLSURL: srv.URL + "/other/index.m3u8"}
	if err := p404.HLSReady(context.Background()); err == nil {
		t.Fatal("404 must not be ready")
	}
}

func TestSnapshotModTime(t *testing.T) {
	dir := t.TempDir()
	p := &LiveProbes{SnapshotPath: filepath.Join(dir, "live.jpg")}
	if _, ok := p.SnapshotModTime(); ok {
		t.Fatal("missing file reported as present")
	}
	mt := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if err := os.WriteFile(p.SnapshotPath, []byte{0xFF, 0xD8, 0xFF, 0xD9}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p.SnapshotPath, mt, mt); err != nil {
		t.Fatal(err)
	}
	if got, ok := p.SnapshotModTime(); !ok || !got.Equal(mt) {
		t.Fatalf("mtime = %v %v", got, ok)
	}
}
