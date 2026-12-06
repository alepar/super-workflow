package wftest

import (
	"os"
	"slices"
	"sync"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// HeadlessLaunch records one child launch received by FakeHeadless.Start.
type HeadlessLaunch struct {
	Argv      []string
	Env       []string
	Dir       string
	Brief     string
	StdinPath string
	Out       string
	ErrLog    string
	Status    string
}

// FakeHeadless is an in-process wf.HeadlessProcess for Sim: no child OS
// process is started.
//
// Owns: the recorded launches, stopped handles, default process state and any
// injected start error.
// Does not: execute a CLI binary or touch external credentials.
// Extend by: a new scripted behaviour is one setter here.
type FakeHeadless struct {
	mu       sync.Mutex
	launches []HeadlessLaunch
	stopped  []wf.HeadlessStartedData
	exited   map[int]bool
	state    wf.HeadlessState
	startErr error
}

// NewFakeHeadless returns a FakeHeadless whose launched children report
// wf.HeadlessRunning until Stop is called or SetState changes the default.
func NewFakeHeadless() *FakeHeadless {
	return &FakeHeadless{exited: map[int]bool{}, state: wf.HeadlessRunning}
}

// SetState sets the wf.HeadlessState reported for launches that have not been
// stopped.
func (f *FakeHeadless) SetState(state wf.HeadlessState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

// SetStartError makes Start fail with err.
func (f *FakeHeadless) SetStartError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startErr = err
}

// Launches returns a copy of all recorded launches in start order.
func (f *FakeHeadless) Launches() []HeadlessLaunch {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HeadlessLaunch, len(f.launches))
	for i, l := range f.launches {
		l.Argv = slices.Clone(l.Argv)
		l.Env = slices.Clone(l.Env)
		out[i] = l
	}
	return out
}

// Stopped returns a copy of all Stop calls in order.
func (f *FakeHeadless) Stopped() []wf.HeadlessStartedData {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stopped)
}

// Start implements wf.HeadlessProcess.
func (f *FakeHeadless) Start(argv, env []string, dir, stdinPath, stdoutPath, stderrPath, statusPath string) (int, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return 0, 0, f.startErr
	}
	var brief string
	if stdinPath != "" {
		if raw, err := os.ReadFile(stdinPath); err == nil {
			brief = string(raw)
		}
	}
	f.launches = append(f.launches, HeadlessLaunch{
		Argv:      slices.Clone(argv),
		Env:       slices.Clone(env),
		Dir:       dir,
		Brief:     brief,
		StdinPath: stdinPath,
		Out:       stdoutPath,
		ErrLog:    stderrPath,
		Status:    statusPath,
	})
	return 5000 + len(f.launches), 1, nil
}

// State implements wf.HeadlessProcess.
func (f *FakeHeadless) State(h wf.HeadlessStartedData) wf.HeadlessState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h.Pid <= 0 || f.exited[h.Pid] {
		return wf.HeadlessExited
	}
	return f.state
}

// Stop implements wf.HeadlessProcess.
func (f *FakeHeadless) Stop(h wf.HeadlessStartedData) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, h)
	if h.Pid > 0 {
		f.exited[h.Pid] = true
	}
	return nil
}

// Sandboxed implements wf.HeadlessProcess.
func (*FakeHeadless) Sandboxed() string { return "" }

// WithHeadless configures a Sim with Cap(n) to play a coordinator on
// coordinatorHarness that launches cross-harness units via single-shot
// headless SpawnWith using h (or a default FakeHeadless when h is nil).
// Units on the coordinator's own harness continue to run via Started and
// PromptFetch.
func WithHeadless(coordinatorHarness string, h *FakeHeadless) Option {
	if coordinatorHarness == "" {
		panic("wftest: WithHeadless needs a non-empty coordinator harness name")
	}
	return Option{func(s *Sim) {
		s.headlessHarness = coordinatorHarness
		s.headless = h
	}}
}
