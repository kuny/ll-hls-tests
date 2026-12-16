// Package api は LiveServer の HTTP ルーティング（画面・静止画・状態 API）を提供する。
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"llhlslab/liveserver/internal/experiment"
)

// Experiment は実験マネージャのうち API が使う部分。
type Experiment interface {
	Status() experiment.Status
	SetEnabled(enabled bool, keyframeSec *int) (experiment.Status, bool, error)
}

// Options は Handler の依存。
type Options struct {
	WebDir          string // index.html と static/ を含む
	SnapshotPath    string // /data/live.jpg
	PlaceholderPath string // 待機用 JPEG
	Experiment      Experiment
	HLS             http.Handler // /hls/ 以下
	Location        *time.Location
	Logger          *log.Logger
}

// NewHandler はルーティング済みのハンドラを返す。登録外のパスは 404、メソッド違いは 405。
func NewHandler(o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = log.Default()
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeFile(w, r, filepath.Join(o.WebDir, "index.html"))
	})
	static := http.StripPrefix("/static/", http.FileServer(http.Dir(filepath.Join(o.WebDir, "static"))))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // ディレクトリ一覧を出さない
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		static.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /live.jpg", o.serveSnapshot)
	if o.HLS != nil {
		mux.Handle("/hls/", o.HLS)
	}
	mux.HandleFunc("GET /api/experiment", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, o.Experiment.Status())
	})
	// PUT は同一オリジンのみ（Sec-Fetch-Site / Origin を検査）。CORS ヘッダーは一切返さない。
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})
	}))
	mux.Handle("PUT /api/experiment", cop.Handler(http.HandlerFunc(o.putExperiment)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

type putRequest struct {
	Enabled *bool `json:"enabled"`
	// KeyframeIntervalSec は任意。FFmpeg A のキーフレーム間隔（秒、整数）。範囲は Manager が検証する。
	KeyframeIntervalSec *int `json:"keyframeIntervalSec"`
}

func (o Options) putExperiment(w http.ResponseWriter, r *http.Request) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	var req putRequest
	if err := dec.Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if _, err := dec.Token(); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: trailing data"})
		return
	}
	if req.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `field "enabled" (boolean) is required`})
		return
	}
	st, changed, err := o.Experiment.SetEnabled(*req.Enabled, req.KeyframeIntervalSec)
	switch {
	case errors.Is(err, experiment.ErrKeyframeOutOfRange):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case errors.Is(err, experiment.ErrKeyframeConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	code := http.StatusOK
	if changed {
		code = http.StatusAccepted // 状態変更は非同期に進む
	}
	writeJSON(w, code, st)
}

// serveSnapshot は atomic rename 済みの live.jpg を返す。無ければ待機用 JPEG。
func (o Options) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	data, mtime, err := readFile(o.SnapshotPath)
	source := "live"
	if err != nil {
		data, mtime, err = readFile(o.PlaceholderPath)
		source = "placeholder"
		if err != nil {
			o.Logger.Printf("live.jpg: placeholder unavailable: %v", err)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "snapshot unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	// 完成した JPEG（SOI で始まり EOI で終わる）以外は配信しない。
	if !bytes.HasPrefix(data, []byte{0xFF, 0xD8}) || !bytes.HasSuffix(data, []byte{0xFF, 0xD9}) {
		o.Logger.Printf("live.jpg: %s image is not a complete JPEG (%d bytes)", source, len(data))
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "snapshot incomplete", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Snapshot-Source", source)
	if source == "live" {
		h.Set("X-Snapshot-Updated-At", mtime.In(o.Location).Format(time.RFC3339Nano))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func readFile(path string) ([]byte, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !fi.Mode().IsRegular() {
		return nil, time.Time{}, errors.New("not a regular file")
	}
	// 開いたファイルは rename で差し替えられても同じ内容のまま読める。
	data, err := io.ReadAll(io.LimitReader(f, 32<<20))
	return data, fi.ModTime(), err
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
