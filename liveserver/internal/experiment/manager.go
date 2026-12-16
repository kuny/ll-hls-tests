package experiment

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"syscall"
	"time"
)

// Config は Manager の設定。ゼロ値の時間は既定値で補う。
type Config struct {
	// Publisher はキーフレーム間隔（秒）から FFmpeg A のコマンドを作る。
	Publisher func(keyframeSec int) Command
	Snapshot  Command // FFmpeg B

	// キーフレーム間隔（秒）の既定値と許容範囲。開始要求ごとに範囲内で変更できる。
	DefaultKeyframeSec int
	MinKeyframeSec     int
	MaxKeyframeSec     int

	StartTimeout        time.Duration // ON から Running までの上限
	StopGrace           time.Duration // SIGTERM 後に SIGKILL へ移るまでの猶予
	PollInterval        time.Duration // 起動中の確認間隔
	HealthInterval      time.Duration // Running 中の監視間隔
	SnapshotMaxAttempts int           // FFmpeg B の起動試行回数上限（起動中のみ）
	SnapshotRetryDelay  time.Duration
	SnapshotStaleAfter  time.Duration // Running 中に JPEG が更新されない上限
	HLSFailAfter        time.Duration // Running 中に HLS 確認が失敗し続ける上限
	ProbeTimeout        time.Duration // 1 回の HLS 確認の上限

	// Preflight が非 nil の場合、開始要求はこのエラーで失敗する。
	Preflight error
	Location  *time.Location
	Logger    *log.Logger
}

func (c *Config) setDefaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.StartTimeout, 30*time.Second)
	def(&c.StopGrace, 5*time.Second)
	def(&c.PollInterval, 200*time.Millisecond)
	def(&c.HealthInterval, time.Second)
	def(&c.SnapshotRetryDelay, time.Second)
	def(&c.SnapshotStaleAfter, 10*time.Second)
	def(&c.HLSFailAfter, 10*time.Second)
	def(&c.ProbeTimeout, 5*time.Second)
	if c.MinKeyframeSec <= 0 {
		c.MinKeyframeSec = 1
	}
	if c.MaxKeyframeSec < c.MinKeyframeSec {
		c.MaxKeyframeSec = c.MinKeyframeSec
	}
	if c.DefaultKeyframeSec < c.MinKeyframeSec || c.DefaultKeyframeSec > c.MaxKeyframeSec {
		c.DefaultKeyframeSec = c.MinKeyframeSec
	}
	if c.SnapshotMaxAttempts <= 0 {
		c.SnapshotMaxAttempts = 3
	}
	if c.Location == nil {
		c.Location = time.Local
	}
	if c.Logger == nil {
		c.Logger = log.Default()
	}
}

// Manager は実験セッションを直列に管理する。
//
// 不変条件:
//   - FFmpeg A/B はそれぞれ最大 1 プロセス（起動・停止は単一の制御ループのみが行う）。
//   - セッションの寿命は HTTP 要求ではなく制御ループのコンテキストに従う。
//   - セッションは自身の世代番号が現在の世代と一致するときだけ状態を更新できる。
type Manager struct {
	cfg    Config
	runner Runner
	probes Probes
	now    func() time.Time

	mu       sync.Mutex
	desired  bool
	keyframe int    // 次回（目標 ON 中は現在）のセッションのキーフレーム間隔（秒）
	st       Status // Enabled/SnapshotUpdatedAt/SnapshotCurrent/ServerTime は Status() で算出
	wake     chan struct{}
	started  bool
	done     chan struct{}
}

// NewManager は Manager を作る。Run を呼ぶまで状態は変化しない。
func NewManager(cfg Config, runner Runner, probes Probes) *Manager {
	cfg.setDefaults()
	m := &Manager{
		cfg:    cfg,
		runner: runner,
		probes: probes,
		now:    time.Now,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	m.keyframe = cfg.DefaultKeyframeSec
	m.st.State = StateStopped
	m.st.StateChangedAt = m.now()
	return m
}

// Done は Run の終了（全子プロセス回収済み）で close される。
func (m *Manager) Done() <-chan struct{} { return m.done }

// Status は最新状態のコピーを返す。
func (m *Manager) Status() Status {
	m.mu.Lock()
	s := m.st
	s.Enabled = m.desired
	s.KeyframeIntervalSec = m.keyframe
	s.KeyframeRange = [2]int{m.cfg.MinKeyframeSec, m.cfg.MaxKeyframeSec}
	m.mu.Unlock()

	loc := m.cfg.Location
	s.ServerTime = m.now().In(loc)
	s.StateChangedAt = s.StateChangedAt.In(loc)
	if s.SessionStartedAt != nil {
		t := s.SessionStartedAt.In(loc)
		s.SessionStartedAt = &t
	}
	if mt, ok := m.probes.SnapshotModTime(); ok {
		t := mt.In(loc)
		s.SnapshotUpdatedAt = &t
		active := s.State == StateStarting || s.State == StateRunning
		s.SnapshotCurrent = active && s.SessionStartedAt != nil && mt.After(*s.SessionStartedAt)
	}
	return s
}

// ErrKeyframeOutOfRange は範囲外のキーフレーム間隔。
var ErrKeyframeOutOfRange = errors.New("keyframe interval out of range")

// ErrKeyframeConflict は目標 ON のまま別のキーフレーム間隔を要求したとき。
// 実行中のセッションは変更せず、OFF にしてから指定し直す。
var ErrKeyframeConflict = errors.New("experiment is enabled with a different keyframe interval; turn it OFF first")

// SetEnabled は目標状態を設定する。同じ目標を何度指定しても副作用は 1 回だけ（冪等）。
// keyframeSec が非 nil なら次回セッションのキーフレーム間隔（秒）も設定する。
// 目標 ON の間は間隔を変更できない（同じ値の指定は冪等に受け付ける）。
// changed は目標状態または設定が実際に変わったかどうか。
func (m *Manager) SetEnabled(enabled bool, keyframeSec *int) (st Status, changed bool, err error) {
	m.mu.Lock()
	if keyframeSec != nil && *keyframeSec != m.keyframe {
		k := *keyframeSec
		if k < m.cfg.MinKeyframeSec || k > m.cfg.MaxKeyframeSec {
			m.mu.Unlock()
			return m.Status(), false, fmt.Errorf("%w: %d (allowed %d-%d)", ErrKeyframeOutOfRange, k, m.cfg.MinKeyframeSec, m.cfg.MaxKeyframeSec)
		}
		if m.desired && enabled {
			m.mu.Unlock()
			return m.Status(), false, ErrKeyframeConflict
		}
		m.keyframe = k
		changed = true
	}
	if m.desired != enabled {
		m.desired = enabled
		changed = true
	}
	// Error 状態の子プロセスは回収済みなので、OFF はエラー表示の解除のみ行う。
	if !enabled && m.st.State == StateError {
		m.setStateLocked(StateStopped)
		m.st.Error = nil
		m.st.Retryable = false
		changed = true
	}
	m.mu.Unlock()
	if changed {
		m.poke()
	}
	return m.Status(), changed, nil
}

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) setStateLocked(s State) {
	if m.st.State != s {
		m.cfg.Logger.Printf("experiment: gen=%d state %s -> %s", m.st.Generation, m.st.State, s)
		m.st.State = s
		m.st.StateChangedAt = m.now()
	}
}

// update は世代が一致するときだけ fn を適用する。
func (m *Manager) update(gen uint64, fn func(s *Status)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st.Generation != gen {
		return false
	}
	fn(&m.st)
	return true
}

func (m *Manager) msSince(t0 time.Time) *int64 {
	v := m.now().Sub(t0).Milliseconds()
	return &v
}

type session struct {
	gen    uint64
	cancel context.CancelFunc
	done   chan struct{}
}

// Run は制御ループ。ctx が終了すると実行中のセッションを停止・回収してから戻る。
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		panic("experiment: Run called twice")
	}
	m.started = true
	m.mu.Unlock()
	defer close(m.done)

	var sess *session
	for {
		m.mu.Lock()
		desired := m.desired
		m.mu.Unlock()

		switch {
		case desired && sess == nil && ctx.Err() == nil:
			sess = m.startSession(ctx)
		case !desired && sess != nil:
			m.stopSession(sess)
			sess = nil
		}

		var sessDone <-chan struct{}
		if sess != nil {
			sessDone = sess.done
		}
		select {
		case <-ctx.Done():
			if sess != nil {
				m.stopSession(sess)
			}
			return
		case <-m.wake:
		case <-sessDone:
			// セッションが自ら終了した（エラー）。後始末は完了している。
			sess = nil
		}
	}
}

func (m *Manager) startSession(parent context.Context) *session {
	ctx, cancel := context.WithCancel(parent)
	t0 := m.now()
	m.mu.Lock()
	m.st.Generation++
	gen := m.st.Generation
	m.st.Error = nil
	m.st.Retryable = false
	m.st.PublisherRunning = false
	m.st.SnapshotRunning = false
	m.st.HLSReady = false
	m.st.Timings = Timings{}
	m.st.SessionStartedAt = &t0
	keyframe := m.keyframe
	m.st.SessionKeyframeSec = &keyframe
	m.setStateLocked(StateStarting)
	m.mu.Unlock()
	m.cfg.Logger.Printf("experiment: gen=%d keyframe interval %ds", gen, keyframe)

	s := &session{gen: gen, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		m.runSession(ctx, gen, t0, keyframe)
	}()
	return s
}

func (m *Manager) stopSession(s *session) {
	m.update(s.gen, func(st *Status) {
		if st.State == StateStarting || st.State == StateRunning {
			m.setStateLocked(StateStopping)
		}
	})
	s.cancel()
	<-s.done
	m.update(s.gen, func(st *Status) {
		if st.State == StateStopping {
			m.setStateLocked(StateStopped)
		}
	})
}

func (m *Manager) runSession(ctx context.Context, gen uint64, t0 time.Time, keyframe int) {
	var pub, snap Process
	err := m.startup(ctx, gen, t0, keyframe, &pub, &snap)
	if err == nil {
		err = m.monitor(ctx, gen, pub, snap)
	}
	// 停止順: FFmpeg B → FFmpeg A。キャンセル済みでも必ず回収する。
	m.stopProcess(gen, "ffmpeg-b", snap, func(s *Status) { s.SnapshotRunning = false })
	m.stopProcess(gen, "ffmpeg-a", pub, func(s *Status) { s.PublisherRunning = false })
	m.update(gen, func(s *Status) { s.HLSReady = false })

	if err != nil && ctx.Err() == nil {
		m.cfg.Logger.Printf("experiment: gen=%d failed: %v", gen, err)
		msg := err.Error()
		m.mu.Lock()
		if m.st.Generation == gen {
			// 自動再起動はしない。目標状態を OFF に戻し、ON 操作を明示的な再試行とする。
			m.desired = false
			m.st.Error = &msg
			m.st.Retryable = true
			m.setStateLocked(StateError)
		}
		m.mu.Unlock()
	}
}

var errCanceled = errors.New("canceled")

func exitError(name string, p Process) error {
	msg := fmt.Sprintf("%s exited unexpectedly", name)
	if e := p.ExitErr(); e != nil {
		msg += ": " + e.Error()
	}
	if l := p.LastLog(); l != "" {
		msg += " (last log: " + l + ")"
	}
	return errors.New(msg)
}

func (m *Manager) startup(ctx context.Context, gen uint64, t0 time.Time, keyframe int, pubOut, snapOut *Process) error {
	if m.cfg.Preflight != nil {
		return fmt.Errorf("preflight check failed: %w", m.cfg.Preflight)
	}
	sctx, cancel := context.WithTimeout(ctx, m.cfg.StartTimeout)
	defer cancel()
	timeoutErr := func(stage string, last error) error {
		if ctx.Err() != nil {
			return errCanceled
		}
		e := fmt.Sprintf("startup timed out after %s while waiting for %s", m.cfg.StartTimeout, stage)
		if last != nil {
			e += ": " + last.Error()
		}
		return errors.New(e)
	}

	pub, err := m.runner.Start("ffmpeg-a", m.cfg.Publisher(keyframe))
	if err != nil {
		return fmt.Errorf("start ffmpeg-a: %w", err)
	}
	*pubOut = pub
	m.update(gen, func(s *Status) { s.PublisherRunning = true })

	tick := time.NewTicker(m.cfg.PollInterval)
	defer tick.Stop()

	// 1. RTSP パスに publisher が現れるまで待つ（MediaMTX の起動とは別に確認する）。
	var lastErr error
	for {
		if lastErr = m.probes.RTSPReady(sctx); lastErr == nil {
			break
		}
		select {
		case <-pub.Done():
			return exitError("ffmpeg-a", pub)
		case <-sctx.Done():
			return timeoutErr("RTSP publish", lastErr)
		case <-tick.C:
		}
	}
	m.update(gen, func(s *Status) { s.Timings.RTSPReadyMs = m.msSince(t0) })

	// 2. FFmpeg B を起動し、新しい JPEG と LL-HLS の PART を待つ。
	var snap Process
	attempts := 0
	startSnap := func() error {
		attempts++
		p, err := m.runner.Start("ffmpeg-b", m.cfg.Snapshot)
		if err != nil {
			return fmt.Errorf("start ffmpeg-b: %w", err)
		}
		snap = p
		*snapOut = p
		m.update(gen, func(s *Status) {
			s.SnapshotRunning = true
			s.Timings.SnapshotAttempts = attempts
		})
		return nil
	}
	if err := startSnap(); err != nil {
		return err
	}

	var haveJPEG, haveHLS bool
	lastErr = nil
	for {
		if !haveJPEG {
			// 前回セッションの JPEG は判定に使わない（mtime がセッション開始より後のみ）。
			if mt, ok := m.probes.SnapshotModTime(); ok && mt.After(t0) {
				haveJPEG = true
				m.update(gen, func(s *Status) { s.Timings.FirstSnapshotMs = m.msSince(t0) })
			}
		}
		if !haveHLS {
			pctx, pcancel := context.WithTimeout(sctx, m.cfg.ProbeTimeout)
			lastErr = m.probes.HLSReady(pctx)
			pcancel()
			if lastErr == nil {
				haveHLS = true
				m.update(gen, func(s *Status) {
					s.HLSReady = true
					s.Timings.HLSReadyMs = m.msSince(t0)
				})
			}
		}
		if haveJPEG && haveHLS {
			// Running の直前にもう一度プロセスの生存を確認する。
			select {
			case <-pub.Done():
				return exitError("ffmpeg-a", pub)
			case <-snap.Done():
				return exitError("ffmpeg-b", snap)
			default:
			}
			ok := m.update(gen, func(s *Status) {
				s.Timings.RunningMs = m.msSince(t0)
				m.setStateLocked(StateRunning)
			})
			if !ok || ctx.Err() != nil {
				return errCanceled
			}
			return nil
		}

		select {
		case <-pub.Done():
			return exitError("ffmpeg-a", pub)
		case <-snap.Done():
			m.update(gen, func(s *Status) { s.SnapshotRunning = false })
			if haveJPEG || attempts >= m.cfg.SnapshotMaxAttempts {
				return fmt.Errorf("%w (attempt %d/%d)", exitError("ffmpeg-b", snap), attempts, m.cfg.SnapshotMaxAttempts)
			}
			m.cfg.Logger.Printf("experiment: gen=%d ffmpeg-b exited before first JPEG, retrying (%d/%d): %v",
				gen, attempts, m.cfg.SnapshotMaxAttempts, exitError("ffmpeg-b", snap))
			select {
			case <-time.After(m.cfg.SnapshotRetryDelay):
			case <-sctx.Done():
				return timeoutErr("ffmpeg-b retry", nil)
			case <-pub.Done():
				return exitError("ffmpeg-a", pub)
			}
			if err := startSnap(); err != nil {
				return err
			}
		case <-sctx.Done():
			stage := "LL-HLS playlist with PART"
			if !haveJPEG {
				stage = "first JPEG of this session"
			}
			return timeoutErr(stage, lastErr)
		case <-tick.C:
		}
	}
}

// monitor は Running 中の異常を検出する。ctx 終了（OFF/シャットダウン）では nil を返す。
func (m *Manager) monitor(ctx context.Context, gen uint64, pub, snap Process) error {
	tick := time.NewTicker(m.cfg.HealthInterval)
	defer tick.Stop()
	var hlsFailSince time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pub.Done():
			return exitError("ffmpeg-a", pub)
		case <-snap.Done():
			return exitError("ffmpeg-b", snap)
		case <-tick.C:
		}
		now := m.now()
		if mt, ok := m.probes.SnapshotModTime(); !ok || now.Sub(mt) > m.cfg.SnapshotStaleAfter {
			return fmt.Errorf("snapshot not updated for more than %s", m.cfg.SnapshotStaleAfter)
		}
		pctx, cancel := context.WithTimeout(ctx, m.cfg.ProbeTimeout)
		err := m.probes.HLSReady(pctx)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			hlsFailSince = time.Time{}
			continue
		}
		if hlsFailSince.IsZero() {
			hlsFailSince = now
			m.cfg.Logger.Printf("experiment: gen=%d HLS check failed: %v", gen, err)
		} else if now.Sub(hlsFailSince) > m.cfg.HLSFailAfter {
			return fmt.Errorf("LL-HLS unavailable for more than %s: %w", m.cfg.HLSFailAfter, err)
		}
	}
}

// stopProcess は SIGTERM → 猶予後 SIGKILL で停止し、必ず回収（Wait 完了）を待つ。
func (m *Manager) stopProcess(gen uint64, name string, p Process, mark func(*Status)) {
	if p == nil {
		return
	}
	select {
	case <-p.Done():
	default:
		m.cfg.Logger.Printf("experiment: gen=%d stopping %s pid=%d", gen, name, p.PID())
		_ = p.Signal(syscall.SIGTERM)
		t := time.NewTimer(m.cfg.StopGrace)
		select {
		case <-p.Done():
			t.Stop()
		case <-t.C:
			m.cfg.Logger.Printf("experiment: gen=%d %s did not exit in %s, killing", gen, name, m.cfg.StopGrace)
			_ = p.Kill()
			<-p.Done()
		}
	}
	m.update(gen, mark)
}
