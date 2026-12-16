package experiment

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// ExecRunner は os/exec で子プロセスを起動する（引数配列で渡し、シェルは使わない）。
type ExecRunner struct {
	Logger *log.Logger
}

func (r ExecRunner) logger() *log.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return log.Default()
}

// Start はプロセスを起動し、回収用の goroutine を開始する。
func (r ExecRunner) Start(name string, c Command) (Process, error) {
	cmd := exec.Command(c.Path, c.Args...)
	cmd.Env = append(os.Environ(), c.Env...)
	lw := &lineWriter{logger: r.logger(), prefix: name}
	cmd.Stdout = lw
	cmd.Stderr = lw
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProcess{cmd: cmd, done: make(chan struct{}), lw: lw}
	r.logger().Printf("%s: started pid=%d", name, cmd.Process.Pid)
	go func() {
		err := cmd.Wait()
		lw.flush()
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		r.logger().Printf("%s: exited pid=%d: %v", name, cmd.Process.Pid, describeExit(err))
		close(p.done)
	}()
	return p, nil
}

func describeExit(err error) string {
	if err == nil {
		return "status 0"
	}
	return err.Error()
}

type execProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	lw   *lineWriter
	mu   sync.Mutex
	err  error
}

func (p *execProcess) PID() int              { return p.cmd.Process.Pid }
func (p *execProcess) Done() <-chan struct{} { return p.done }
func (p *execProcess) Signal(s os.Signal) error {
	return p.cmd.Process.Signal(s)
}
func (p *execProcess) Kill() error     { return p.cmd.Process.Kill() }
func (p *execProcess) LastLog() string { return p.lw.last() }
func (p *execProcess) ExitErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// lineWriter は子プロセスの出力を行単位でログへ流し、最後の行を保持する。
type lineWriter struct {
	logger *log.Logger
	prefix string
	mu     sync.Mutex
	buf    bytes.Buffer
	lastLn string
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(b)
	for {
		i := bytes.IndexByte(w.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf.Next(i+1)), "\r\n")
		w.emit(line)
	}
	if w.buf.Len() > 64*1024 { // 改行のない巨大出力を抑制
		w.emit(w.buf.String())
		w.buf.Reset()
	}
	return len(b), nil
}

func (w *lineWriter) emit(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	w.logger.Printf("%s: %s", w.prefix, line)
	if strings.HasPrefix(line, "Last message repeated") {
		return // 直前の行の方がエラー表示として有用
	}
	if len(line) > 300 {
		line = line[:300]
	}
	w.lastLn = line
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		w.emit(w.buf.String())
		w.buf.Reset()
	}
}

func (w *lineWriter) last() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastLn
}
