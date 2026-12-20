package wf

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// HeadlessSupervisorVerb is the hidden subcommand the spawn verb re-executes
// the workflow binary as: the supervisor of one headless child. CLIWithEnv
// runs it before anything else; a binary whose main is not MainWith or CLI
// dispatches it with RunHeadlessSupervisor. It is not listed in usage.
const HeadlessSupervisorVerb = "__headless-supervisor"

// headlessBeat is how often the supervisor touches its heartbeat file (a
// var: a test seam). The starter hands it to the supervisor, so the readers
// in this binary and the supervisor agree. A heartbeat older than
// headlessStaleBeats beats with no exit recorded is HeadlessUnknown.
var headlessBeat = 5 * time.Second

const headlessStaleBeats = 4

// headlessStartWait is how long the spawn verb waits for the supervisor to
// record the child's start (a var: a test seam).
var headlessStartWait = 10 * time.Second

// headlessPoll is how often the supervisor checks for a stop request and the
// end of the child's group.
const headlessPoll = 200 * time.Millisecond

// headlessStatus is the supervisor's status file: the child's pid and start
// time once it runs, then its exit. Err is why the child could not start.
type headlessStatus struct {
	// Starting: a supervisor holds the launch and has not started the child
	// yet. Whoever creates the status file owns the launch (claimHeadlessLaunch).
	Starting bool      `json:",omitempty"`
	Pid      int       `json:",omitempty"`
	Start    uint64    `json:",omitempty"`
	Exited   bool      `json:",omitempty"`
	Code     int       `json:",omitempty"`
	At       time.Time `json:",omitzero"`
	Err      string    `json:",omitempty"`
	// Quiet: nothing of this launch runs or can start any more. The child
	// exited and its process group is empty, or no child was ever started.
	// Exited alone says only that the child itself exited: its tool
	// processes may still run, while the supervisor stops them.
	Quiet bool `json:",omitempty"`
	// MCPFailed records MCP servers that failed initialization in the child's
	// byte-0 init event when init health checking is enabled.
	MCPFailed []harness.HeadlessMCPServer `json:",omitempty"`
	// MCPToolViolations records per-server minimum MCP tool count violations
	// observed in the child's byte-0 init event.
	MCPToolViolations []harness.MCPToolCountViolation `json:",omitempty"`
	// MCPParityMismatch records any discrepancy between a forked or resumed
	// child's byte-0 init event and its expected parent/prior InitSnapshot.
	MCPParityMismatch *harness.ForkMCPParityDiff `json:",omitempty"`
}

// supervisorInitPolicy is written beside a child's status file
// (<status>.init-policy.json) and passed to HeadlessSupervisorVerb via
// --init-policy whenever byte-0 MCP or tool parity checks apply.
type supervisorInitPolicy struct {
	Harness      string                `json:"harness"`
	CheckFailed  bool                  `json:"checkFailed,omitempty"`
	MinMCPTools  map[string]int        `json:"minMCPTools,omitempty"`
	ExpectedInit *harness.InitSnapshot `json:"expectedInit,omitempty"`
	ExpectKind   string                `json:"expectKind,omitempty"` // "fork" or "resume"
	CrossModel   bool                  `json:"crossModel,omitempty"`
}

func (p supervisorInitPolicy) active() bool {
	return p.Harness != "" && (p.CheckFailed || len(p.MinMCPTools) > 0 || (p.ExpectedInit != nil && p.ExpectedInit.Observed))
}

type initEvalResult struct {
	Failed         []harness.HeadlessMCPServer
	ToolViolations []harness.MCPToolCountViolation
	ParityMismatch *harness.ForkMCPParityDiff
}

func (r initEvalResult) hasFault() bool {
	return len(r.Failed) > 0 || len(r.ToolViolations) > 0 || r.ParityMismatch != nil
}

func evalInitPolicy(pol supervisorInitPolicy, init harness.HeadlessInit) initEvalResult {
	if !init.Observed {
		return initEvalResult{}
	}
	var res initEvalResult
	if pol.CheckFailed {
		res.Failed = init.FailedMCP()
	}
	if len(pol.MinMCPTools) > 0 {
		res.ToolViolations = init.MinToolViolations(pol.MinMCPTools)
	}
	if pol.ExpectedInit != nil && pol.ExpectedInit.Observed {
		res.ParityMismatch = init.CompareParityWith(*pol.ExpectedInit, !pol.CrossModel)
	}
	return res
}

func formatToolViolations(vs []harness.MCPToolCountViolation) string {
	var b strings.Builder
	for i, v := range vs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(escapeControl(v.Server))
		b.WriteString(" (got ")
		b.WriteString(strconv.Itoa(v.GotCount))
		b.WriteString(" tools, want >= ")
		b.WriteString(strconv.Itoa(v.WantMin))
		if v.Status != "" {
			b.WriteString(", status: ")
			b.WriteString(escapeControl(v.Status))
		}
		b.WriteByte(')')
	}
	return b.String()
}

func formatParityDiff(expectKind string, d *harness.ForkMCPParityDiff) string {
	if d == nil {
		return ""
	}
	baselineLabel := "parent"
	if expectKind == "resume" {
		baselineLabel = "prior"
	}
	var b strings.Builder
	appendPart := func(part string) {
		if part == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(part)
	}
	if len(d.MissingServers) > 0 {
		var sb strings.Builder
		sb.WriteString("missing connected MCP server(s): ")
		for i, s := range d.MissingServers {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeControl(s))
		}
		appendPart(sb.String())
	}
	if len(d.ExtraServers) > 0 {
		var sb strings.Builder
		sb.WriteString("unexpected connected MCP server(s): ")
		for i, s := range d.ExtraServers {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeControl(s))
		}
		appendPart(sb.String())
	}
	if len(d.ToolCountDiffs) > 0 {
		var sb strings.Builder
		sb.WriteString("MCP tool count changed: ")
		for i, cd := range d.ToolCountDiffs {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeControl(cd.Server))
			sb.WriteString(" (")
			sb.WriteString(baselineLabel)
			sb.WriteByte(' ')
			sb.WriteString(strconv.Itoa(cd.ParentCount))
			sb.WriteString(" -> child ")
			sb.WriteString(strconv.Itoa(cd.ChildCount))
			sb.WriteByte(')')
		}
		appendPart(sb.String())
	}
	if d.ToolsDigestDiff {
		appendPart(fmt.Sprintf("tool inventory changed (%s %d tools -> child %d tools)", baselineLabel, d.ParentToolCount, d.ChildToolCount))
	}
	return b.String()
}

func formatInitEvalFault(expectKind string, eval initEvalResult) string {
	var b strings.Builder
	appendPart := func(part string) {
		if part == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(part)
	}
	if len(eval.Failed) > 0 {
		appendPart(formatFailedMCP(eval.Failed))
	}
	if len(eval.ToolViolations) > 0 {
		appendPart("minimum MCP tools not met: " + formatToolViolations(eval.ToolViolations))
	}
	if eval.ParityMismatch != nil {
		appendPart(formatParityDiff(expectKind, eval.ParityMismatch))
	}
	return b.String()
}

func headlessInitPolicyPath(status string) string { return status + ".init-policy.json" }

func readInitPolicy(path string) (supervisorInitPolicy, error) {
	var pol supervisorInitPolicy
	b, err := os.ReadFile(path)
	if err != nil {
		return pol, err
	}
	return pol, json.Unmarshal(b, &pol)
}

func writeInitPolicy(status string, pol supervisorInitPolicy) error {
	b, err := json.Marshal(pol)
	if err != nil {
		return err
	}
	path := headlessInitPolicyPath(status)
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return werr
	}
	return os.Rename(tmp.Name(), path)
}

// headlessAlivePath is the supervisor's heartbeat file, beside its status
// file, so any process that shares the filesystem can judge it in whatever
// PID namespace it runs.
func headlessAlivePath(status string) string { return status + ".alive" }

// headlessStopPath is the stop request the supervisor watches.
func headlessStopPath(status string) string { return status + ".stop" }

// startSupervised starts this binary as the supervisor of argv in its own
// session, its diagnostics appended to the child's stderr file, and waits
// for it to record the child's start.
func startSupervised(argv, env []string, dir, stdin, stdout, stderr, status string) (int, uint64, error) {
	return startSupervisedWithPolicy(argv, env, dir, stdin, stdout, stderr, status, "", "")
}

func startSupervisedWithMCP(argv, env []string, dir, stdin, stdout, stderr, status, mcpHarness string) (int, uint64, error) {
	return startSupervisedWithPolicy(argv, env, dir, stdin, stdout, stderr, status, mcpHarness, "")
}

func startSupervisedWithPolicy(argv, env []string, dir, stdin, stdout, stderr, status, mcpHarness, initPolicyPath string) (int, uint64, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, 0, err
	}
	for _, p := range []string{status, headlessAlivePath(status), headlessStopPath(status)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, 0, err
		}
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 0, 0, err
	}
	defer null.Close()
	log, err := os.OpenFile(stderr, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, 0, err
	}
	defer log.Close()
	args := []string{HeadlessSupervisorVerb, "--status", status, "--dir", dir, "--stdin", stdin, "--stdout", stdout, "--stderr", stderr, "--beat", headlessBeat.String()}
	if initPolicyPath != "" {
		args = append(args, "--init-policy", initPolicyPath)
	} else if mcpHarness != "" {
		args = append(args, "--check-mcp-harness", mcpHarness)
	}
	args = append(append(args, "--"), argv...)
	cmd := exec.Command(exe, args...)
	// The supervisor passes its environment to the child unchanged, so it is
	// started with the child's.
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = childenv.For(childenv.Command, env), null, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, 0, err
	}
	sup := cmd.Process.Pid
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }() // reaped if it ends while this process lives
	for deadline := time.Now().Add(headlessStartWait); ; {
		if st, err := readHeadlessStatus(status); err == nil {
			switch {
			case st.Err != "":
				return 0, 0, errors.New(st.Err) // the caller names what it started
			case st.Pid > 0:
				return st.Pid, st.Start, nil
			}
		}
		select {
		case <-exited:
			if st, err := readHeadlessStatus(status); err == nil && (st.Pid > 0 || st.Err != "") {
				continue // it wrote the status just before it ended
			}
			return 0, 0, fmt.Errorf("the headless supervisor (%s %s) ended before starting %s; see %s", exe, HeadlessSupervisorVerb, argv[0], stderr)
		case <-time.After(headlessPoll / 4):
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-sup, syscall.SIGKILL)
			return 0, 0, fmt.Errorf("the headless supervisor did not start %s within %s; see %s", argv[0], headlessStartWait, stderr)
		}
	}
}

// supervisedState is a supervised child's state from its supervisor's files:
// exited when it recorded the exit or its status file is gone, running on a
// fresh heartbeat (a supervisor that holds the launch and has not started
// the child yet among them), else unknown.
func supervisedState(status string) HeadlessState {
	st, err := readHeadlessStatus(status)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return HeadlessExited
	case err != nil:
		return HeadlessUnknown
	case st.Exited || st.Err != "":
		return HeadlessExited
	}
	if supervisorBeats(status) {
		return HeadlessRunning
	}
	return HeadlessUnknown
}

// supervisorBeats reports whether the supervisor of status touched its
// heartbeat file within the stale bound: it is still there.
func supervisorBeats(status string) bool {
	info, err := os.Stat(headlessAlivePath(status))
	return err == nil && time.Since(info.ModTime()) <= headlessStaleBeats*headlessBeat
}

// supervisedQuiet reports whether the supervisor of status said nothing of
// its launch runs or can start any more (headlessStatus.Quiet). It is the
// supervisor's word alone: a reader that cannot see the child's pids, or a
// supervisor that died before it said so, gets false.
func supervisedQuiet(status string) bool {
	st, err := readHeadlessStatus(status)
	return err == nil && st.Quiet
}

func readHeadlessStatus(path string) (headlessStatus, error) {
	var st headlessStatus
	b, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// writeHeadlessStatus replaces path atomically: a temporary file, fsync,
// rename, so a reader sees the old status or the new one.
func writeHeadlessStatus(path string, st headlessStatus) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return werr
	}
	return os.Rename(tmp.Name(), path)
}

// claimHeadlessLaunch creates the status file path holding st, and reports
// false when it already exists. The file's creation is the fence of one
// launch: a supervisor creates it before it starts the child, and a verb
// that gives the launch up creates it instead (abandonHeadlessLaunch), so
// exactly one of them holds the launch and a supervisor that comes second
// starts nothing. The file is linked into place whole, so no reader sees it
// empty.
func claimHeadlessLaunch(path string, st headlessStatus) (bool, error) {
	b, err := json.Marshal(st)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(b)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return false, werr
	}
	switch err := os.Link(tmp.Name(), path); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrExist):
		return false, nil
	default:
		return false, err
	}
}

// headlessAbandoned is the Err of a launch given up before any supervisor
// held it.
const headlessAbandoned = "the launch was given up before its supervisor started a child"

// abandonHeadlessLaunch gives up the launch of status if no supervisor holds
// it yet: after it, a supervisor of that launch starts no child. It does
// nothing to a launch a supervisor holds, which the stop request reaches.
func abandonHeadlessLaunch(status string) error {
	_, err := claimHeadlessLaunch(status, headlessStatus{Exited: true, Code: 127, At: time.Now(), Err: headlessAbandoned, Quiet: true})
	return err
}

// touch sets path's modification time to now, creating it if need be.
func touch(path string) error {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, nil, 0o600)
}

// RunHeadlessSupervisor is the hidden verb: it starts `-- argv...` in --dir
// in its own session, stdin from --stdin, stdout and stderr appended to
// their files, and supervises it. It records the child's pid and start
// time in --status, touches the heartbeat file every --beat, and on a stop
// request sends the child's process group SIGTERM, then SIGKILL after
// killGrace. When the child exits it records the exit code and time, then
// stays while any of the child's group remains, so a stop still reaches its
// tool processes. A child that cannot start is recorded with Err. It exits
// 0 once it is done, 2 on a usage or write error (reported on stderr, the
// child's log).
func RunHeadlessSupervisor(args []string, stderr io.Writer) int {
	code := runHeadlessSupervisor(args, stderr)
	if code != 0 {
		fmt.Fprintf(stderr, "%s exited %d\n", HeadlessSupervisorVerb, code)
	}
	return code
}

func runHeadlessSupervisor(args []string, stderr io.Writer) int {
	var status, dir, stdin, stdout, errPath, mcpHarness, initPolicyPath string
	var argv []string
	beat := headlessBeat
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			argv = args[i+1:]
			break
		}
		if i+1 >= len(args) {
			fmt.Fprintf(stderr, "%s: %s needs a value\n", HeadlessSupervisorVerb, args[i])
			return 2
		}
		v := args[i+1]
		switch args[i] {
		case "--status":
			status = v
		case "--dir":
			dir = v
		case "--stdin":
			stdin = v
		case "--stdout":
			stdout = v
		case "--stderr":
			errPath = v
		case "--check-mcp-harness":
			mcpHarness = v
		case "--init-policy":
			initPolicyPath = v
		case "--beat":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "%s: --beat %q: want a positive duration\n", HeadlessSupervisorVerb, v)
				return 2
			}
			beat = d
		default:
			fmt.Fprintf(stderr, "%s: unexpected argument %q\n", HeadlessSupervisorVerb, args[i])
			return 2
		}
		i++
	}
	if status == "" || stdin == "" || stdout == "" || errPath == "" || len(argv) == 0 {
		fmt.Fprintf(stderr, "usage: %s --status <path> --dir <dir> --stdin <path> --stdout <path> --stderr <path> [--beat <d>] -- argv...\n", HeadlessSupervisorVerb)
		return 2
	}
	var pol supervisorInitPolicy
	switch {
	case initPolicyPath != "":
		loaded, err := readInitPolicy(initPolicyPath)
		if err != nil {
			fmt.Fprintf(stderr, "%s: --init-policy %s: %v\n", HeadlessSupervisorVerb, initPolicyPath, err)
			return 2
		}
		pol = loaded
	case mcpHarness != "":
		pol = supervisorInitPolicy{Harness: mcpHarness, CheckFailed: true}
	}
	// The launch is this supervisor's only once it created the status file:
	// one given up meanwhile, or held by another supervisor, starts nothing.
	_ = touch(headlessAlivePath(status))
	if mine, err := claimHeadlessLaunch(status, headlessStatus{Starting: true}); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", HeadlessSupervisorVerb, err)
		return 2
	} else if !mine {
		fmt.Fprintf(stderr, "%s: the launch of %s is given up or held by another supervisor: starting nothing\n", HeadlessSupervisorVerb, status)
		return 0
	}
	fail := func(err error) int {
		if werr := writeHeadlessStatus(status, headlessStatus{Exited: true, Code: 127, At: time.Now(), Err: err.Error(), Quiet: true}); werr != nil {
			fmt.Fprintf(stderr, "%s: %v\n", HeadlessSupervisorVerb, werr)
			return 2
		}
		return 0
	}
	in, err := os.Open(stdin)
	if err != nil {
		return fail(err)
	}
	defer in.Close()
	out, err := os.OpenFile(stdout, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer out.Close()
	errf, err := os.OpenFile(errPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer errf.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, in, out, errf
	cmd.Env = childenv.InDir(childenv.For(childenv.Command, os.Environ()), dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	pid := cmd.Process.Pid
	running := headlessStatus{Pid: pid, Start: procStart(pid)}
	_ = touch(headlessAlivePath(status))
	if err := writeHeadlessStatus(status, running); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", HeadlessSupervisorVerb, err)
		_ = syscall.Kill(-pid, syscall.SIGKILL) // unrecorded, it would run unwatched
		_ = cmd.Wait()
		return 2
	}
	done := make(chan int, 1)
	go func() { done <- exitCode(cmd.Wait(), cmd.ProcessState) }()
	tick := time.NewTicker(headlessPoll)
	defer tick.Stop()
	exited, lastBeat := false, time.Now()
	initChecked := !pol.active()
	var end headlessStatus
	var termAt time.Time
	checkInit := func() {
		if initChecked {
			return
		}
		hl := harness.HeadlessFor(normalizeHarness(pol.Harness))
		if hl == nil {
			initChecked = true
			return
		}
		init := hl.ReadInit(stdout)
		if !init.Observed {
			return
		}
		initChecked = true
		eval := evalInitPolicy(pol, init)
		if eval.hasFault() {
			running.MCPFailed = eval.Failed
			running.MCPToolViolations = eval.ToolViolations
			running.MCPParityMismatch = eval.ParityMismatch
			_ = writeHeadlessStatus(status, running)
			if len(eval.Failed) > 0 && len(eval.ToolViolations) == 0 && eval.ParityMismatch == nil {
				fmt.Fprintf(stderr, "%s: child (pid %d) failed MCP server init: %s\n", HeadlessSupervisorVerb, pid, formatFailedMCP(eval.Failed))
			} else {
				fmt.Fprintf(stderr, "%s: child (pid %d) failed MCP init policy: %s\n", HeadlessSupervisorVerb, pid, formatInitEvalFault(pol.ExpectKind, eval))
			}
			if !exited && termAt.IsZero() {
				termAt = time.Now()
				_ = syscall.Kill(-pid, syscall.SIGTERM)
			}
		}
	}
	for {
		select {
		case code := <-done:
			exited = true
			checkInit()
			end = running
			end.Exited, end.Code, end.At = true, code, time.Now()
			if err := writeHeadlessStatus(status, end); err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", HeadlessSupervisorVerb, err)
			}
		case <-tick.C:
			if !exited {
				checkInit()
			}
		}
		if exited && !groupMembers(pid) {
			// The whole group is gone, by an observation that succeeded
			// (groupMembers is true for a group that could not be
			// observed): only now is the launch quiet.
			end.Quiet = true
			if err := writeHeadlessStatus(status, end); err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", HeadlessSupervisorVerb, err)
			}
			return 0
		}
		if now := time.Now(); now.Sub(lastBeat) >= beat {
			_ = touch(headlessAlivePath(status))
			lastBeat = now
		}
		if termAt.IsZero() {
			if _, err := os.Stat(headlessStopPath(status)); err == nil {
				termAt = time.Now()
				_ = syscall.Kill(-pid, syscall.SIGTERM)
			}
		} else if time.Since(termAt) >= killGrace {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
}

// exitCode is a finished command's exit code: 128 plus the signal for one a
// signal ended.
func exitCode(err error, ps *os.ProcessState) int {
	if err == nil || ps == nil {
		if err != nil {
			return 1
		}
		return 0
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}
