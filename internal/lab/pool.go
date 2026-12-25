package lab

import (
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alexou8/relab/internal/proc"
)

// WorkerCommand builds the command for one worker process bound to a run. The
// command must end up in ServeWorker, with the database and the recovery timing
// of the lab that starts it.
type WorkerCommand func(runID uuid.UUID, scenarioPath string) *exec.Cmd

// pool supervises an experiment's worker processes.
//
// It restarts a worker that dies, which is what makes a crash scenario mean
// anything: without supervision the pool can tolerate exactly as many crashes
// as it has workers, and the scenario would be measuring the pool size rather
// than ReLab's recovery. Every real deployment restarts workers, so an
// unsupervised pool would also be testing a system nobody runs.
//
// A worker that exits cleanly is not replaced: its run is over.
type pool struct {
	lab          *Lab
	runID        uuid.UUID
	scenarioPath string
	limit        int
	output       *tail
	// failed receives at most one error: the workers cannot be kept running.
	failed chan error

	mu       sync.Mutex
	procs    map[int]*exec.Cmd
	restarts int
	stopping bool
	stopped  chan struct{}
	wg       sync.WaitGroup
}

func newPool(l *Lab, runID uuid.UUID, scenarioPath string, limit int) *pool {
	return &pool{
		lab: l, runID: runID, scenarioPath: scenarioPath, limit: limit,
		output: &tail{through: l.WorkerOutput}, failed: make(chan error, 1),
		procs: map[int]*exec.Cmd{}, stopped: make(chan struct{}),
	}
}

func (p *pool) start(count int) error {
	if p.lab.Worker == nil {
		return fmt.Errorf("lab: no way to start a worker process was configured")
	}
	for slot := 0; slot < count; slot++ {
		if err := p.launch(slot); err != nil {
			return fmt.Errorf("lab: start worker %d of %d: %w", slot+1, count, err)
		}
	}
	return nil
}

// launch starts one worker and supervises it until the pool is stopped.
func (p *pool) launch(slot int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping {
		return nil
	}
	cmd := p.lab.Worker(p.runID, p.scenarioPath)
	cmd.Stdout, cmd.Stderr = p.output, p.output
	// Its own process group, so stopping the pool cannot signal this process.
	proc.Isolate(cmd)
	// A handler may leave a child of its own holding the output pipe open.
	cmd.WaitDelay = time.Second
	// Never written to. It closes when this process ends, however it ends, and
	// that is how a worker finds out that nobody is left to stop it.
	if _, err := cmd.StdinPipe(); err != nil {
		return err
	}
	cmd.Env = append(cmd.Environ(), envLeash+"=1")
	if err := cmd.Start(); err != nil {
		return err
	}
	p.procs[slot] = cmd
	p.wg.Add(1)
	go p.supervise(slot, cmd)
	return nil
}

func (p *pool) supervise(slot int, cmd *exec.Cmd) {
	defer p.wg.Done()
	err := cmd.Wait()

	p.mu.Lock()
	delete(p.procs, slot)
	if err == nil || p.stopping {
		p.mu.Unlock()
		return
	}
	p.restarts++
	restarts := p.restarts
	p.mu.Unlock()
	if restarts > p.limit {
		p.fail(fmt.Errorf("lab: workers ended %d times without finishing run %s (last: %w)%s",
			restarts, p.runID, err, p.output.quote()))
		return
	}
	// It died, killed by the scenario most likely. The pause keeps a worker
	// that fails on start from spinning.
	select {
	case <-p.stopped:
		return
	case <-time.After(100 * time.Millisecond):
	}
	if err := p.launch(slot); err != nil {
		p.fail(fmt.Errorf("lab: restart worker %d: %w", slot+1, err))
	}
}

func (p *pool) fail(err error) {
	select {
	case p.failed <- err:
	default:
	}
}

const (
	// leaveTimeout is how long workers are given to notice that their run is
	// over, which they do on their next poll.
	leaveTimeout = 2 * time.Second
	// gracefulStopTimeout is how long they have after being asked.
	gracefulStopTimeout = 3 * time.Second
)

// stop returns once no worker process is left.
func (p *pool) stop() {
	p.mu.Lock()
	p.stopping = true
	close(p.stopped)
	p.mu.Unlock()

	drained := make(chan struct{})
	go func() { defer close(drained); p.wg.Wait() }()
	// Leaving by itself is the only way a worker can say goodbye on Windows,
	// which has nothing to ask it with.
	if waitFor(drained, leaveTimeout) {
		return
	}
	p.each(func(cmd *exec.Cmd) {
		if err := proc.TerminateGroup(cmd); err != nil {
			// It has already gone, or this platform cannot ask it to.
			_ = proc.KillGroup(cmd)
		}
	})
	if waitFor(drained, gracefulStopTimeout) {
		return
	}
	// A worker that will not leave must not hold up the suite.
	p.each(func(cmd *exec.Cmd) { _ = proc.KillGroup(cmd) })
	<-drained
}

func (p *pool) each(fn func(*exec.Cmd)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, cmd := range p.procs {
		fn(cmd)
	}
}

func waitFor(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// tail keeps the end of what it is written, and optionally passes it on.
type tail struct {
	mu      sync.Mutex
	through io.Writer
	last    []byte
}

const tailSize = 2048

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = append(t.last, p...)
	if extra := len(t.last) - tailSize; extra > 0 {
		t.last = append([]byte(nil), t.last[extra:]...)
	}
	if t.through != nil {
		return t.through.Write(p)
	}
	return len(p), nil
}

func (t *tail) quote() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := strings.TrimSpace(string(t.last))
	if text == "" {
		return ""
	}
	return "; the end of their output was:\n" + text
}
