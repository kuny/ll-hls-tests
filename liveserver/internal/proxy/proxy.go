// Package proxy は MediaMTX の LL-HLS を同一オリジンへ中継する。
// 上流は固定。HLS データの生成・保存・再分割・再エンコードは行わない。
package proxy

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Options はプロキシの設定。
type Options struct {
	// Upstream は MediaMTX の HLS オリジン（例: http://mediamtx:8888）。パスは無視する。
	Upstream *url.URL
	// Prefix はブラウザ側のプレフィックス（例: /hls）。上流へは除去して転送する。
	Prefix string
	// StreamPath は許可するストリームのパス（例: test）。
	StreamPath string
	// Ready が false のとき 503 を返す（配信未開始・停止・準備中）。
	Ready func() bool
	// Timeout は 1 リクエストの上限。LL-HLS のブロッキングリロードより十分長くする。
	Timeout time.Duration
	Logger  *log.Logger
}

// fileName は MediaMTX が生成するプレイリスト・初期化セグメント・セグメント・パートの名前。
var fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// New は HLS 用ハンドラを返す。
func New(o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = log.Default()
	}
	if o.Timeout <= 0 {
		o.Timeout = 20 * time.Second
	}
	up := &url.URL{Scheme: o.Upstream.Scheme, Host: o.Upstream.Host}
	streamPrefix := o.Prefix + "/" + o.StreamPath + "/"

	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		DisableCompression:    true, // 透過的な gzip 展開をしない
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: o.Timeout,
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = up.Scheme
			pr.Out.URL.Host = up.Host
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, o.Prefix)
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery // _HLS_msn / _HLS_part / _HLS_skip をそのまま転送
			pr.Out.Host = up.Host
			// 上流で圧縮させない。資格情報は上流へ渡さない。Range / If-* はそのまま転送する。
			pr.Out.Header.Del("Accept-Encoding")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Origin")
			pr.SetXForwarded()
		},
		Transport:     transport,
		FlushInterval: -1, // バッファせず即時に書き出す
		ModifyResponse: func(resp *http.Response) error {
			h := resp.Header
			for k := range h {
				if strings.HasPrefix(http.CanonicalHeaderKey(k), "Access-Control-") {
					h.Del(k) // CORS は許可しない
				}
			}
			// MediaMTX v1.22.1 は cookieCheck の Set-Cookie を返す。プロキシは Cookie を上流へ渡さないため、
			// ブラウザにも保存させない（セッションは MediaMTX が付ける ?session= クエリで維持される）。
			h.Del("Set-Cookie")
			if loc := h.Get("Location"); loc != "" {
				if nl, ok := rewriteLocation(loc, up, o.Prefix); ok {
					h.Set("Location", nl)
				} else {
					h.Del("Location")
				}
			}
			// セッションをまたいで同名のセグメントが古いまま使われないよう、すべてキャッシュさせない。
			h.Set("Cache-Control", "no-store")
			h.Del("Expires")
			h.Set("X-Content-Type-Options", "nosniff")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			switch {
			case errors.Is(r.Context().Err(), context.Canceled):
				// クライアントが中断した。上流への要求もキャンセル済み。
				return
			case errors.Is(r.Context().Err(), context.DeadlineExceeded):
				o.Logger.Printf("hls proxy: timeout %s: %v", r.URL.Path, err)
				httpError(w, http.StatusGatewayTimeout, "upstream timeout")
			default:
				o.Logger.Printf("hls proxy: upstream error %s: %v", r.URL.Path, err)
				httpError(w, http.StatusBadGateway, "upstream unavailable")
			}
		},
		ErrorLog: o.Logger,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			httpError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		// エスケープされたパス（%2F 等）や想定外の階層は拒否する。
		if r.URL.RawPath != "" || !strings.HasPrefix(r.URL.Path, streamPrefix) ||
			!fileName.MatchString(strings.TrimPrefix(r.URL.Path, streamPrefix)) {
			httpError(w, http.StatusNotFound, "not found")
			return
		}
		if o.Ready != nil && !o.Ready() {
			w.Header().Set("Retry-After", "1")
			httpError(w, http.StatusServiceUnavailable, "stream not available (experiment is not running)")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), o.Timeout)
		defer cancel()
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

func rewriteLocation(loc string, up *url.URL, prefix string) (string, bool) {
	u, err := url.Parse(loc)
	if err != nil {
		return "", false
	}
	if u.IsAbs() || u.Host != "" {
		if u.Host != up.Host {
			return "", false // 内部以外への誘導はしない
		}
		u.Scheme, u.Host = "", ""
	}
	if strings.HasPrefix(u.Path, "/") {
		u.Path = prefix + u.Path
		u.RawPath = ""
	}
	return u.String(), true
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, code)
}
