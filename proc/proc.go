package proc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/logger"
)

type Spec struct {
	Path string // executable; bare names resolve via PATH
	Args []string
	Dir  string
	Env  []string // nil inherits the parent environment

	Health       func(ctx context.Context) error
	ReadyTimeout time.Duration // default 60s (model loads are slow on first run)
	PollInterval time.Duration // default 300ms

	Restart  RestartPolicy // zero value: never restart
	LogLines int           // stdout+stderr ring size; default 100
	Stdout   io.Writer     // optional tee of the child's stdout (the ring still captures it)
	Stderr   io.Writer     // optional tee of the child's stderr

	OnExit func(err error, willRestart bool)
}

type RestartPolicy struct {
	MaxRestarts int           // consecutive relaunches before giving up; 0 = never restart
	Backoff     time.Duration // first delay, doubling per consecutive failure, capped at 30s
}

const restartResetAfter = time.Minute

type Process struct {
	spec Spec

	mu       sync.Mutex
	cmd      *exec.Cmd
	logs     *ring
	life     *lifetime
	stopped  bool
	finalErr error

	stopOnce sync.Once
	stopCh   chan struct{} // closed by Stop; interrupts the restart backoff
	done     chan struct{} // closed when supervision ends (no further restarts)
}

func Start(ctx context.Context, spec Spec) (*Process, error) {
	if spec.Path == "" {
		return nil, fault.New("invalid_spec", "proc: Spec.Path is empty")
	}
	if spec.ReadyTimeout == 0 {
		spec.ReadyTimeout = 60 * time.Second
	}
	if spec.PollInterval == 0 {
		spec.PollInterval = 300 * time.Millisecond
	}
	if spec.LogLines == 0 {
		spec.LogLines = 100
	}
	p := &Process{spec: spec, logs: newRing(spec.LogLines), stopCh: make(chan struct{}), done: make(chan struct{})}

	exited, err := p.launch(ctx)
	if err != nil {
		return nil, err
	}
	go p.supervise(exited)
	return p, nil
}

const drainWait = time.Second

func (p *Process) launch(ctx context.Context) (chan error, error) {
	cmd := exec.Command(p.spec.Path, p.spec.Args...)
	cmd.Dir = p.spec.Dir
	cmd.Env = p.spec.Env
	configureSysProc(cmd)

	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("proc: start %s: %w", p.spec.Path, err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_, _ = outR.Close(), outW.Close()
		return nil, fmt.Errorf("proc: start %s: %w", p.spec.Path, err)
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	err = cmd.Start()
	_, _ = outW.Close(), errW.Close()
	if err != nil {
		_, _ = outR.Close(), errR.Close()
		return nil, fmt.Errorf("proc: start %s: %w", p.spec.Path, err)
	}

	p.mu.Lock()
	p.cmd = cmd
	if p.life == nil {
		p.life = newLifetime()
	}
	life := p.life
	p.mu.Unlock()
	life.attach(cmd)

	exited := make(chan error, 1)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		var wg sync.WaitGroup
		wg.Go(func() { drainToRing(teeTo(outR, p.spec.Stdout), p.logs) })
		wg.Go(func() { drainToRing(teeTo(errR, p.spec.Stderr), p.logs) })
		wg.Wait()
	}()
	go func() {
		werr := cmd.Wait()
		select {
		case <-drained:
		case <-time.After(drainWait):
		}
		_, _ = outR.Close(), errR.Close()
		exited <- werr
	}()

	if p.spec.Health == nil {
		return exited, nil
	}

	deadline := time.Now().Add(p.spec.ReadyTimeout)
	for {
		// Asked before the health check is believed, and again after it: a
		// child that has exited cannot be what answered. On a port something
		// else is listening on - another llama-server, a leftover from a crash
		// - a healthy answer would otherwise hand back a Process whose child is
		// dead, pointing at a stranger's model, and the launch error is also the
		// only one carrying the log tail that says "couldn't bind".
		select {
		case werr := <-exited:
			return nil, fmt.Errorf("proc: %s exited before becoming healthy (%v)\n%s", p.spec.Path, werr, p.logsTail())
		default:
		}
		hctx, cancel := context.WithTimeout(ctx, p.spec.PollInterval*4)
		herr := p.spec.Health(hctx)
		cancel()
		if herr == nil {
			select {
			case werr := <-exited:
				return nil, fmt.Errorf("proc: %s exited before becoming healthy (%v)\n%s", p.spec.Path, werr, p.logsTail())
			default:
			}
			return exited, nil
		}
		select {
		case werr := <-exited:
			return nil, fmt.Errorf("proc: %s exited before becoming healthy (%v)\n%s", p.spec.Path, werr, p.logsTail())
		case <-ctx.Done():
			p.reap(exited)
			return nil, ctx.Err()
		default:
		}
		if time.Now().After(deadline) {
			p.reap(exited)
			return nil, fmt.Errorf("proc: %s not healthy within %s\n%s", p.spec.Path, p.spec.ReadyTimeout, p.logsTail())
		}
		select {
		case <-time.After(p.spec.PollInterval):
		case <-ctx.Done():
			p.reap(exited)
			return nil, ctx.Err()
		}
	}
}

func (p *Process) supervise(exited chan error) {
	restarts := 0
	launchedAt := time.Now()
	for {
		werr := <-exited

		p.mu.Lock()
		stopped := p.stopped
		p.mu.Unlock()
		if stopped {
			p.finish(nil)
			return
		}

		if time.Since(launchedAt) > restartResetAfter {
			restarts = 0
		}
		willRestart := restarts < p.spec.Restart.MaxRestarts
		if p.spec.OnExit != nil {
			p.spec.OnExit(werr, willRestart)
		}
		if !willRestart {
			p.finish(werr)
			return
		}

		backoff := p.spec.Restart.Backoff
		if backoff <= 0 {
			backoff = time.Second
		}
		backoff = min(backoff<<restarts, 30*time.Second)
		restarts++
		logger.Warn("proc: child exited - restarting", "path", p.spec.Path, "attempt", restarts, "backoff", backoff.String(), "err", errStr(werr))
		select {
		case <-time.After(backoff):
		case <-p.stopCh: // Stop must not wait out a 30s backoff
			p.finish(nil)
			return
		}

		p.mu.Lock()
		stopped = p.stopped
		p.mu.Unlock()
		if stopped {
			p.finish(nil)
			return
		}

		var err error
		exited, err = p.launch(context.Background())
		if err != nil {
			p.mu.Lock()
			stopped = p.stopped
			p.mu.Unlock()
			if stopped { // Stop killed the relaunch mid-health-wait: not a failure
				p.finish(nil)
				return
			}
			if p.spec.OnExit != nil {
				p.spec.OnExit(err, false)
			}
			p.finish(err)
			return
		}
		launchedAt = time.Now()
	}
}

func (p *Process) finish(err error) {
	p.mu.Lock()
	p.finalErr = err
	life := p.life
	p.life = nil
	p.mu.Unlock()
	life.release()
	close(p.done)
}

func (p *Process) Stop(ctx context.Context) error {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.stopOnce.Do(func() { close(p.stopCh) })
	p.terminate()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Process) terminate() {
	p.mu.Lock()
	cmd := p.cmd
	life := p.life
	p.mu.Unlock()
	terminateTree(life, cmd)
}

func (p *Process) Done() <-chan struct{} { return p.done }

func (p *Process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.finalErr
}

func (p *Process) PID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

func (p *Process) Logs() []string { return p.logs.lines() }

func (p *Process) logsTail() string { return strings.Join(p.logs.lines(), "\n") }

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type ring struct {
	mu    sync.Mutex
	buf   []string
	start int
	n     int
}

func newRing(max int) *ring { return &ring{buf: make([]string, max)} }

func (r *ring) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n < len(r.buf) {
		r.buf[(r.start+r.n)%len(r.buf)] = line
		r.n++
		return
	}
	r.buf[r.start] = line
	r.start = (r.start + 1) % len(r.buf)
}

func (r *ring) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, r.n)
	for i := 0; i < r.n; i++ {
		out = append(out, r.buf[(r.start+i)%len(r.buf)])
	}
	return out
}

func teeTo(r io.Reader, w io.Writer) io.Reader {
	if w == nil {
		return r
	}
	return io.TeeReader(r, w)
}

func drainToRing(pipe io.Reader, r *ring) {
	sc := bufio.NewScanner(pipe)
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
	for sc.Scan() {
		r.add(sc.Text())
	}
}

// PortTaken reports whether a child said it could not have the port it was
// given. There is no code to read - it is a line of the child's own output,
// which Start puts in its error - so this is the wording of the three systems
// it runs on. A caller that picked the port itself can pick another and try
// again; the race is unavoidable, because the listener that proved the port
// free has to be closed before the child can bind it.
func PortTaken(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"couldn't bind", "could not bind", "address already in use", "address in use", "only one usage of each socket address"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (p *Process) reap(exited <-chan error) {
	p.terminate()
	<-exited //nolint:errcheck
}
