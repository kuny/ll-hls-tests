package experiment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ---- fake world: 子プロセスと MediaMTX/ファイルの振る舞いを模擬する ----

type world struct {
	mu         sync.Mutex
	events     []string
	alive      map[string]int
	maxAlive   map[string]int
	starts     map[string]int
	nextPID    int
	rtspReady  bool
	hlsReady   bool
	jpegOn     bool // ffmpeg-b 生存中に JPEG を書き続けるか
	lastJPEG   time.Time
	ignoreTerm map[string]bool
	crashNext  map[string]int // 次の n 回の起動で即時異常終了
	crashAll   map[string]bool
	startErr   map[string]error
	last       map[string]*fakeProc
}

func newWorld() *world {
	return &world{
		alive: map[string]int{}, maxAlive: map[string]int{}, starts: map[string]int{},
		rtspReady: true, hlsReady: true, jpegOn: true,
		ignoreTerm: map[string]bool{}, crashNext: map[string]int{}, crashAll: map[string]bool{},
		startErr: map[string]error{}, last: map[string]*fakeProc{},
	}
}

func (w *world) log(format string, a ...any) {
	w.events = append(w.events, fmt.Sprintf(format, a...))
}

func (w *world) Events() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.events...)
}

func (w *world) Alive(name string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.alive[name]
}

// crash は最後に起動した name のプロセスを外部から異常終了させる。
func (w *world) crash(name string) {
	w.mu.Lock()
	p := w.last[name]
	w.mu.Unlock()
	p.exit(errors.New("signal: killed"))
}

func (w *world) set(fn func(w *world)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn(w)
}

type fakeProc struct {
	w       *world
	name    string
	pid     int
	done    chan struct{}
	once    sync.Once
	exitErr error
	crasher bool // 起動直後に異常終了する（JPEG を書かない）
}

func (w *world) Start(name string, _ Command) (Process, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.startErr[name]; err != nil {
		return nil, err
	}
	w.nextPID++
	p := &fakeProc{w: w, name: name, pid: w.nextPID, done: make(chan struct{})}
	w.starts[name]++
	w.last[name] = p
	w.alive[name]++
	if w.alive[name] > w.maxAlive[name] {
		w.maxAlive[name] = w.alive[name]
	}
	w.log("start %s", name)
	crash := w.crashAll[name]
	if w.crashNext[name] > 0 {
		w.crashNext[name]--
		crash = true
	}
	if crash {
		p.crasher = true
		go func() {
			time.Sleep(5 * time.Millisecond)
			p.exit(errors.New("exit status 1"))
		}()
	}
	return p, nil
}

func (p *fakeProc) exit(err error) {
	p.once.Do(func() {
		p.w.mu.Lock()
		p.exitErr = err
		p.w.alive[p.name]--
		p.w.log("exit %s", p.name)
		p.w.mu.Unlock()
		close(p.done)
	})
}

func (p *fakeProc) PID() int              { return p.pid }
func (p *fakeProc) Done() <-chan struct{} { return p.done }
func (p *fakeProc) ExitErr() error {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	return p.exitErr
}
func (p *fakeProc) LastLog() string { return "fake log" }
func (p *fakeProc) Signal(sig os.Signal) error {
	p.w.mu.Lock()
	p.w.log("term %s", p.name)
	ignore := p.w.ignoreTerm[p.name]
	p.w.mu.Unlock()
	if sig == syscall.SIGTERM && !ignore {
		go p.exit(errors.New("signal: terminated"))
	}
	return nil
}
func (p *fakeProc) Kill() error {
	p.w.mu.Lock()
	p.w.log("kill %s", p.name)
	p.w.mu.Unlock()
	go p.exit(errors.New("signal: killed"))
	return nil
}

func (w *world) RTSPReady(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.alive["ffmpeg-a"] > 0 && w.rtspReady {
		return nil
	}
	return ErrNotPublished
}

func (w *world) HLSReady(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.alive["ffmpeg-a"] > 0 && w.hlsReady {
		return nil
	}
	return errors.New("no PART")
}

func (w *world) SnapshotModTime() (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if b := w.last["ffmpeg-b"]; b != nil && !b.crasher && w.alive["ffmpeg-b"] > 0 && w.jpegOn {
		w.lastJPEG = time.Now()
	}
	return w.lastJPEG, !w.lastJPEG.IsZero()
}

// ---- helpers ----

func testConfig() Config {
	return Config{
		StartTimeout:        2 * time.Second,
		StopGrace:           200 * time.Millisecond,
		PollInterval:        5 * time.Millisecond,
		HealthInterval:      10 * time.Millisecond,
		SnapshotMaxAttempts: 3,
		SnapshotRetryDelay:  10 * time.Millisecond,
		SnapshotStaleAfter:  time.Second,
		HLSFailAfter:        time.Second,
		ProbeTimeout:        100 * time.Millisecond,
		Logger:              log.New(io.Discard, "", 0),
	}
}

func startManager(t *testing.T, cfg Config, w *world) (*Manager, context.CancelFunc) {
	t.Helper()
	m := NewManager(cfg, w, w)
	ctx, cancel := context.WithCancel(context.Background())
	go m.Run(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-m.Done():
		case <-time.After(5 * time.Second):
			t.Errorf("manager did not shut down")
		}
		if a, b := w.Alive("ffmpeg-a"), w.Alive("ffmpeg-b"); a != 0 || b != 0 {
			t.Errorf("orphan processes after shutdown: a=%d b=%d", a, b)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.maxAlive["ffmpeg-a"] > 1 || w.maxAlive["ffmpeg-b"] > 1 {
			t.Errorf("duplicate processes: %v", w.maxAlive)
		}
	})
	return m, cancel
}

func waitFor(t *testing.T, m *Manager, what string, cond func(Status) bool) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := m.Status()
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s; last status: %+v", what, st)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func stateIs(s State) func(Status) bool { return func(st Status) bool { return st.State == s } }

func indexOf(events []string, e string) int {
	for i, v := range events {
		if v == e {
			return i
		}
	}
	return -1
}

// ---- tests ----

func TestInitialStateStoppedWithoutProcesses(t *testing.T) {
	w := newWorld()
	m, _ := startManager(t, testConfig(), w)
	st := m.Status()
	if st.State != StateStopped || st.Enabled || st.Generation != 0 || st.PublisherRunning || st.SnapshotRunning {
		t.Fatalf("unexpected initial status %+v", st)
	}
	time.Sleep(30 * time.Millisecond)
	if len(w.Events()) != 0 {
		t.Fatalf("processes started without ON: %v", w.Events())
	}
}

func TestStartRunStop(t *testing.T) {
	w := newWorld()
	m, _ := startManager(t, testConfig(), w)

	st, changed := m.SetEnabled(true)
	if !changed || !st.Enabled {
		t.Fatalf("SetEnabled(true) = %+v, %v", st, changed)
	}
	st = waitFor(t, m, "running", stateIs(StateRunning))
	if !st.PublisherRunning || !st.SnapshotRunning || !st.HLSReady || !st.SnapshotCurrent || st.Generation != 1 {
		t.Fatalf("running status incomplete: %+v", st)
	}
	if st.Timings.RTSPReadyMs == nil || st.Timings.FirstSnapshotMs == nil || st.Timings.HLSReadyMs == nil {
		t.Fatalf("timings missing: %+v", st.Timings)
	}

	m.SetEnabled(false)
	st = waitFor(t, m, "stopped", stateIs(StateStopped))
	if st.PublisherRunning || st.SnapshotRunning || st.HLSReady || st.SnapshotCurrent {
		t.Fatalf("stopped status has running flags: %+v", st)
	}
	if st.SnapshotUpdatedAt == nil {
		t.Fatalf("last JPEG time should be kept after stop")
	}
	ev := w.Events()
	want := []string{"start ffmpeg-a", "start ffmpeg-b", "term ffmpeg-b", "exit ffmpeg-b", "term ffmpeg-a", "exit ffmpeg-a"}
	if strings.Join(ev, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v (B must stop before A)", ev, want)
	}
}

func TestSetEnabledIsIdempotent(t *testing.T) {
	w := newWorld()
	m, _ := startManager(t, testConfig(), w)

	var wg sync.WaitGroup
	var mu sync.Mutex
	changes := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, c := m.SetEnabled(true); c {
				mu.Lock()
				changes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	waitFor(t, m, "running", stateIs(StateRunning))
	for i := 0; i < 5; i++ {
		if _, c := m.SetEnabled(true); c {
			t.Fatalf("repeated ON reported a change")
		}
	}
	time.Sleep(30 * time.Millisecond)
	if changes != 1 {
		t.Fatalf("changes = %d, want 1", changes)
	}
	w.mu.Lock()
	starts := map[string]int{"a": w.starts["ffmpeg-a"], "b": w.starts["ffmpeg-b"]}
	w.mu.Unlock()
	if starts["a"] != 1 || starts["b"] != 1 {
		t.Fatalf("starts = %v, want one each", starts)
	}
	if m.Status().Generation != 1 {
		t.Fatalf("generation changed by idempotent ON")
	}
}

func TestOffDuringStartingCancels(t *testing.T) {
	w := newWorld()
	w.rtspReady = false // RTSP がいつまでも準備できない
	m, _ := startManager(t, testConfig(), w)

	m.SetEnabled(true)
	waitFor(t, m, "publisher started", func(st Status) bool { return st.State == StateStarting && st.PublisherRunning })
	m.SetEnabled(false)
	st := waitFor(t, m, "stopped", stateIs(StateStopped))
	if st.Error != nil {
		t.Fatalf("cancellation must not be reported as error: %v", *st.Error)
	}
	if w.Alive("ffmpeg-a") != 0 {
		t.Fatalf("ffmpeg-a not reaped")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.starts["ffmpeg-b"] != 0 {
		t.Fatalf("ffmpeg-b started although RTSP was never ready")
	}
}

func TestPublisherCrashLeadsToErrorAndRetry(t *testing.T) {
	w := newWorld()
	m, _ := startManager(t, testConfig(), w)
	m.SetEnabled(true)
	waitFor(t, m, "running", stateIs(StateRunning))

	// FFmpeg A を外部から強制終了（kill -9 相当）
	w.crash("ffmpeg-a")

	st := waitFor(t, m, "error", stateIs(StateError))
	if st.Enabled || !st.Retryable || st.Error == nil || !strings.Contains(*st.Error, "ffmpeg-a exited") {
		t.Fatalf("unexpected error status: %+v", st)
	}
	if st.PublisherRunning || st.SnapshotRunning || st.HLSReady {
		t.Fatalf("error state must have reaped processes: %+v", st)
	}
	if w.Alive("ffmpeg-a") != 0 || w.Alive("ffmpeg-b") != 0 {
		t.Fatalf("processes not reaped after error")
	}
	// 自動再起動しない
	time.Sleep(50 * time.Millisecond)
	w.mu.Lock()
	if w.starts["ffmpeg-a"] != 1 {
		t.Fatalf("automatic restart happened: %v", w.starts)
	}
	w.mu.Unlock()

	// ON は明示的な再試行
	m.SetEnabled(true)
	st = waitFor(t, m, "running again", stateIs(StateRunning))
	if st.Generation != 2 || st.Error != nil {
		t.Fatalf("retry status: %+v", st)
	}
}

func TestOffClearsError(t *testing.T) {
	w := newWorld()
	w.crashAll["ffmpeg-a"] = true
	m, _ := startManager(t, testConfig(), w)
	m.SetEnabled(true)
	waitFor(t, m, "error", stateIs(StateError))
	st, _ := m.SetEnabled(false)
	if st.State != StateStopped || st.Error != nil {
		t.Fatalf("OFF should clear error: %+v", st)
	}
}

func TestSnapshotRetryIsBounded(t *testing.T) {
	w := newWorld()
	w.crashAll["ffmpeg-b"] = true
	m, _ := startManager(t, testConfig(), w)
	m.SetEnabled(true)
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "ffmpeg-b") || !strings.Contains(*st.Error, "3/3") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.starts["ffmpeg-b"] != 3 {
		t.Fatalf("ffmpeg-b starts = %d, want 3", w.starts["ffmpeg-b"])
	}
	if w.alive["ffmpeg-a"] != 0 {
		t.Fatalf("ffmpeg-a not reaped after snapshot failure")
	}
}

func TestSnapshotRetrySucceeds(t *testing.T) {
	w := newWorld()
	w.crashNext["ffmpeg-b"] = 1
	m, _ := startManager(t, testConfig(), w)
	m.SetEnabled(true)
	st := waitFor(t, m, "running", stateIs(StateRunning))
	if st.Timings.SnapshotAttempts != 2 {
		t.Fatalf("attempts = %d, want 2", st.Timings.SnapshotAttempts)
	}
}

func TestStartTimeoutWhenHLSNeverReady(t *testing.T) {
	w := newWorld()
	w.hlsReady = false
	cfg := testConfig()
	cfg.StartTimeout = 200 * time.Millisecond
	m, _ := startManager(t, cfg, w)
	m.SetEnabled(true)
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "timed out") || !strings.Contains(*st.Error, "LL-HLS") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
}

func TestOldJPEGIsNotUsedForReadiness(t *testing.T) {
	w := newWorld()
	w.jpegOn = false
	w.lastJPEG = time.Now().Add(-time.Minute) // 前回セッションの JPEG
	cfg := testConfig()
	cfg.StartTimeout = 200 * time.Millisecond
	m, _ := startManager(t, cfg, w)

	st := m.Status()
	if st.SnapshotUpdatedAt == nil || st.SnapshotCurrent {
		t.Fatalf("old JPEG should be reported but not as current: %+v", st)
	}
	m.SetEnabled(true)
	st = waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "first JPEG") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	w := newWorld()
	w.ignoreTerm["ffmpeg-a"] = true
	cfg := testConfig()
	cfg.StopGrace = 50 * time.Millisecond
	m, _ := startManager(t, cfg, w)
	m.SetEnabled(true)
	waitFor(t, m, "running", stateIs(StateRunning))
	m.SetEnabled(false)
	waitFor(t, m, "stopped", stateIs(StateStopped))
	ev := w.Events()
	if indexOf(ev, "kill ffmpeg-a") < 0 || indexOf(ev, "kill ffmpeg-a") < indexOf(ev, "term ffmpeg-a") {
		t.Fatalf("expected SIGTERM then SIGKILL for ffmpeg-a: %v", ev)
	}
	if indexOf(ev, "exit ffmpeg-b") > indexOf(ev, "term ffmpeg-a") {
		t.Fatalf("B must be reaped before A is stopped: %v", ev)
	}
}

func TestStaleSnapshotWhileRunningIsError(t *testing.T) {
	w := newWorld()
	cfg := testConfig()
	cfg.SnapshotStaleAfter = 100 * time.Millisecond
	m, _ := startManager(t, cfg, w)
	m.SetEnabled(true)
	waitFor(t, m, "running", stateIs(StateRunning))
	w.set(func(w *world) { w.jpegOn = false })
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "snapshot not updated") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
}

func TestHLSFailureWhileRunningIsError(t *testing.T) {
	w := newWorld()
	cfg := testConfig()
	cfg.HLSFailAfter = 100 * time.Millisecond
	m, _ := startManager(t, cfg, w)
	m.SetEnabled(true)
	waitFor(t, m, "running", stateIs(StateRunning))
	w.set(func(w *world) { w.hlsReady = false })
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "LL-HLS unavailable") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
}

func TestPreflightFailureRefusesStart(t *testing.T) {
	w := newWorld()
	cfg := testConfig()
	cfg.Preflight = errors.New("missing drawtext")
	m, _ := startManager(t, cfg, w)
	m.SetEnabled(true)
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "missing drawtext") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
	if len(w.Events()) != 0 {
		t.Fatalf("processes started despite preflight failure: %v", w.Events())
	}
}

func TestStartErrorIsReported(t *testing.T) {
	w := newWorld()
	w.startErr["ffmpeg-a"] = errors.New("exec: not found")
	m, _ := startManager(t, testConfig(), w)
	m.SetEnabled(true)
	st := waitFor(t, m, "error", stateIs(StateError))
	if !strings.Contains(*st.Error, "not found") {
		t.Fatalf("unexpected error: %s", *st.Error)
	}
}

func TestConcurrentTogglesConverge(t *testing.T) {
	w := newWorld()
	m, _ := startManager(t, testConfig(), w)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < 50; i++ {
				m.SetEnabled(r.Intn(2) == 0)
				time.Sleep(time.Duration(r.Intn(3)) * time.Millisecond)
			}
		}(int64(g))
	}
	wg.Wait()

	m.SetEnabled(true)
	st := waitFor(t, m, "running", stateIs(StateRunning))
	if w.Alive("ffmpeg-a") != 1 || w.Alive("ffmpeg-b") != 1 {
		t.Fatalf("running with wrong process count: a=%d b=%d", w.Alive("ffmpeg-a"), w.Alive("ffmpeg-b"))
	}
	gen := st.Generation
	m.SetEnabled(false)
	waitFor(t, m, "stopped", stateIs(StateStopped))
	if w.Alive("ffmpeg-a") != 0 || w.Alive("ffmpeg-b") != 0 {
		t.Fatalf("processes left after OFF")
	}
	if m.Status().Generation != gen {
		t.Fatalf("generation changed after final OFF")
	}
}

func TestShutdownReapsRunningSession(t *testing.T) {
	w := newWorld()
	m := NewManager(testConfig(), w, w)
	ctx, cancel := context.WithCancel(context.Background())
	go m.Run(ctx)
	m.SetEnabled(true)
	waitFor(t, m, "running", stateIs(StateRunning))
	cancel()
	select {
	case <-m.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}
	if w.Alive("ffmpeg-a") != 0 || w.Alive("ffmpeg-b") != 0 {
		t.Fatalf("orphans after shutdown")
	}
	if st := m.Status(); st.State != StateStopped {
		t.Fatalf("state after shutdown = %s", st.State)
	}
}
