// Package experiment は FFmpeg A（疑似カメラ）と FFmpeg B（RTSP 静止画）の
// 実験セッションを管理する。目標状態（Enabled）と実際の状態（State）を分離し、
// 世代番号で古いセッションの結果が新しい状態を上書きしないようにする。
package experiment

import (
	"context"
	"os"
	"time"
)

// State は配信元の実際の状態。
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateError    State = "error"
)

// Command は起動するプロセスの固定コマンド。シェルは経由しない。
type Command struct {
	Path string
	Args []string
	Env  []string // os.Environ() に追加する "KEY=VALUE"
}

// Process は起動済みの子プロセス。
type Process interface {
	PID() int
	// Done は Wait による回収が完了したときに close される。
	Done() <-chan struct{}
	// ExitErr は Done 後に有効。
	ExitErr() error
	Signal(sig os.Signal) error
	Kill() error
	// LastLog は直近の標準エラー出力（エラー表示用）。
	LastLog() string
}

// Runner は子プロセスを起動する。テストでは fake に差し替える。
type Runner interface {
	Start(name string, cmd Command) (Process, error)
}

// Probes は配信準備の実測確認。
type Probes interface {
	// RTSPReady は RTSP パスに publisher が存在すれば nil。
	RTSPReady(ctx context.Context) error
	// HLSReady はメディアプレイリストに LL-HLS の PART が含まれれば nil。
	HLSReady(ctx context.Context) error
	// SnapshotModTime は live.jpg の mtime。存在しなければ ok=false。
	SnapshotModTime() (t time.Time, ok bool)
}

// Timings はセッション開始からの経過時間（実験観察用）。
type Timings struct {
	RTSPReadyMs      *int64 `json:"rtspReadyMs"`
	FirstSnapshotMs  *int64 `json:"firstSnapshotMs"`
	HLSReadyMs       *int64 `json:"hlsReadyMs"`
	RunningMs        *int64 `json:"runningMs"`
	SnapshotAttempts int    `json:"snapshotAttempts"`
}

// Status は API が返す状態。
type Status struct {
	Enabled           bool       `json:"enabled"`
	State             State      `json:"state"`
	Generation        uint64     `json:"generation"`
	PublisherRunning  bool       `json:"publisherRunning"`
	SnapshotRunning   bool       `json:"snapshotRunning"`
	HLSReady          bool       `json:"hlsReady"`
	SnapshotUpdatedAt *time.Time `json:"snapshotUpdatedAt"`
	// SnapshotCurrent は live.jpg が現在のセッション（Starting/Running）で生成されたものか。
	SnapshotCurrent  bool       `json:"snapshotCurrentSession"`
	Error            *string    `json:"error"`
	Retryable        bool       `json:"retryable"`
	StateChangedAt   time.Time  `json:"stateChangedAt"`
	SessionStartedAt *time.Time `json:"sessionStartedAt"`
	Timings          Timings    `json:"timings"`
	// KeyframeIntervalSec は次回（目標 ON 中は現在）のセッションのキーフレーム間隔（秒）。
	KeyframeIntervalSec int `json:"keyframeIntervalSec"`
	// KeyframeRange は指定可能な範囲 [min, max]（秒）。
	KeyframeRange [2]int `json:"keyframeIntervalRangeSec"`
	// SessionKeyframeSec は直近に開始したセッションが実際に使った間隔（未開始なら null）。
	SessionKeyframeSec *int      `json:"sessionKeyframeIntervalSec"`
	ServerTime         time.Time `json:"serverTime"`
}
