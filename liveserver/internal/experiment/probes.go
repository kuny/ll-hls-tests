package experiment

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// LiveProbes は MediaMTX とファイルシステムを実際に確認する。
type LiveProbes struct {
	RTSPURL      string // rtsp://mediamtx:8554/test
	HLSURL       string // http://mediamtx:8888/test/index.m3u8
	SnapshotPath string // /data/live.jpg
	Client       *http.Client
}

// ErrNotPublished は RTSP パスに publisher がいない（404）ことを示す。
var ErrNotPublished = errors.New("RTSP path not published yet")

// RTSPReady は RTSP DESCRIBE を送り、200 なら publisher が存在すると判断する。
// TCP 接続失敗（MediaMTX 未起動）と 404（パス未準備）を区別してエラーにする。
func (p *LiveProbes) RTSPReady(ctx context.Context) error {
	u, err := url.Parse(p.RTSPURL)
	if err != nil {
		return err
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "554")
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return fmt.Errorf("MediaMTX RTSP unreachable: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	req := "DESCRIBE " + p.RTSPURL + " RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\nUser-Agent: ll-hls-lab-probe\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return fmt.Errorf("RTSP DESCRIBE write: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("RTSP DESCRIBE read: %w", err)
	}
	f := strings.Fields(line)
	if len(f) < 2 || !strings.HasPrefix(f[0], "RTSP/") {
		return fmt.Errorf("unexpected RTSP response %q", strings.TrimSpace(line))
	}
	switch f[1] {
	case "200":
		return nil
	case "404":
		return ErrNotPublished
	default:
		return fmt.Errorf("RTSP DESCRIBE status %s", f[1])
	}
}

// HLSReady はマルチバリアントプレイリストからメディアプレイリストを辿り、
// LL-HLS の #EXT-X-PART が含まれることを確認する。HTTP 200 だけでは準備完了としない。
func (p *LiveProbes) HLSReady(ctx context.Context) error {
	base, err := url.Parse(p.HLSURL)
	if err != nil {
		return err
	}
	body, err := p.get(ctx, base)
	if err != nil {
		return fmt.Errorf("multivariant playlist: %w", err)
	}
	if !strings.HasPrefix(body, "#EXTM3U") {
		return errors.New("multivariant playlist: not an M3U8")
	}
	mediaURI := ""
	if strings.Contains(body, "#EXTINF") || strings.Contains(body, "#EXT-X-PART:") {
		mediaURI = base.String() // 単一のメディアプレイリスト
	} else {
		for _, l := range strings.Split(body, "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !strings.HasPrefix(l, "#") {
				mediaURI = l
				break
			}
		}
	}
	if mediaURI == "" {
		return errors.New("multivariant playlist: no media playlist URI")
	}
	ref, err := url.Parse(mediaURI)
	if err != nil {
		return err
	}
	mu := base.ResolveReference(ref)
	if mu.Host != base.Host {
		return fmt.Errorf("media playlist on unexpected host %q", mu.Host)
	}
	media, err := p.get(ctx, mu)
	if err != nil {
		return fmt.Errorf("media playlist: %w", err)
	}
	if !strings.Contains(media, "#EXT-X-PART:") {
		return errors.New("media playlist has no #EXT-X-PART yet")
	}
	return nil
}

func (p *LiveProbes) get(ctx context.Context, u *url.URL) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return string(b), nil
}

// SnapshotModTime は live.jpg の mtime（実測の更新時刻）を返す。
func (p *LiveProbes) SnapshotModTime() (time.Time, bool) {
	fi, err := os.Stat(p.SnapshotPath)
	if err != nil || !fi.Mode().IsRegular() {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}
