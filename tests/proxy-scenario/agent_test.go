//go:build linux

package proxyscenario

// the scenario's agent: the candidate's 'zrok2 agent start', a child of the test in the scenario's disposable
// environment, with the OpenTelemetry settings in its own environment, which every worker it starts inherits. the test
// talks to it over its socket in that environment, for its version and status, and releases shares with the
// candidate's 'zrok2 agent release share', the normal interface.
//
// a worker is the agent's child, not the test's. the test finds it among the agent's children, in
// /proc/<agent>/task/*/children, by the share token on its command line, and identifies it by its executable and its
// start time, so a later process given the same PID is not taken for it. the test never signals a worker; the agent
// stops it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openziti/zrok/v2/agent/agentGrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	agentWait = 60 * time.Second
	agentStop = 30 * time.Second
)

// agentProcess is the agent the test started
type agentProcess struct {
	*child
	client  agentGrpc.AgentClient
	conn    *grpc.ClientConn
	stopped bool
}

// connectAgent opens a client to the agent's socket in home; the connection is made when it is first used
func connectAgent(home string) (agentGrpc.AgentClient, *grpc.ClientConn, error) {
	conn, err := grpc.NewClient("unix://"+filepath.Join(home, ".zrok2", "agent.socket"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, err
	}
	return agentGrpc.NewAgentClient(conn), conn, nil
}

// awaitVersion waits until the agent answers its version request, and returns what it reports
func (a *agentProcess) awaitVersion() (string, error) {
	deadline := time.Now().Add(agentWait)
	var last error
	for {
		if a.exited() {
			return "", fmt.Errorf("the agent exited (%v) before it answered", a.cmd.ProcessState)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		resp, err := a.client.Version(ctx, &agentGrpc.VersionRequest{})
		cancel()
		if err == nil {
			return resp.GetV(), nil
		}
		last = err
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the agent did not answer within %v: %v", agentWait, last)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// awaitShare waits until the agent reports exactly one share for target, active with a frontend endpoint
func (a *agentProcess) awaitShare(target string) (*agentGrpc.ShareDetail, error) {
	deadline := time.Now().Add(agentWait)
	last := "no status"
	for {
		if a.exited() {
			return nil, fmt.Errorf("the agent exited (%v)", a.cmd.ProcessState)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		resp, err := a.client.Status(ctx, &agentGrpc.StatusRequest{})
		cancel()
		if err == nil {
			var mine []*agentGrpc.ShareDetail
			for _, s := range resp.GetShares() {
				if s.GetBackendEndpoint() == target {
					mine = append(mine, s)
				}
			}
			switch {
			case len(mine) > 1:
				return nil, fmt.Errorf("the agent reports %d shares of '%v'", len(mine), target)
			case len(mine) == 1 && mine[0].GetStatus() == "failed":
				return nil, fmt.Errorf("the agent's share of '%v' failed: %v", target, mine[0].GetFailure().GetLastError())
			case len(mine) == 1 && mine[0].GetStatus() == "active" && mine[0].GetToken() != "" && len(mine[0].GetFrontendEndpoint()) > 0:
				return mine[0], nil
			case len(mine) == 1:
				last = fmt.Sprintf("its share of '%v' is '%v'", target, mine[0].GetStatus())
			default:
				last = fmt.Sprintf("it reports no share of '%v'", target)
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the agent reported no active share of '%v' within %v; last: %v", target, agentWait, last)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// holds reports whether the agent's status lists a share with token
func (a *agentProcess) holds(token string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := a.client.Status(ctx, &agentGrpc.StatusRequest{})
	if err != nil {
		return false, err
	}
	for _, s := range resp.GetShares() {
		if s.GetToken() == token {
			return true, nil
		}
	}
	return false, nil
}

// process is one process the test identified, by PID and start time
type process struct {
	pid     int
	ppid    int
	started string // field 22 of /proc/<pid>/stat
	exe     string
}

// identify reads what the test needs to know a process by later
func identify(pid int) (process, error) {
	started, ppid, err := statFields(pid)
	if err != nil {
		return process{}, err
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return process{}, err
	}
	return process{pid: pid, ppid: ppid, started: started, exe: exe}, nil
}

// readStat reads a process's /proc/<pid>/stat; a test may replace it to make inspection fail
var readStat = func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) }

// statFields returns a process's start time and parent from /proc/<pid>/stat. os.ErrNotExist means the process is
// confirmed gone: no such process, or a zombie; any other error means it could not be inspected.
func statFields(pid int) (started string, ppid int, err error) {
	data, err := readStat(pid)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", 0, os.ErrNotExist
	}
	if err != nil {
		return "", 0, err
	}
	// the command name, in parentheses, may hold spaces; the fields after it are plain
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return "", 0, fmt.Errorf("'/proc/%d/stat' cannot be read", pid)
	}
	fields := strings.Fields(string(data[end+1:]))
	// fields[0] is the state (field 3), fields[1] the parent (4), fields[19] the start time (22)
	if len(fields) < 20 {
		return "", 0, fmt.Errorf("'/proc/%d/stat' cannot be read", pid)
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", 0, os.ErrNotExist
	}
	ppid, err = strconv.Atoi(fields[1])
	return fields[19], ppid, err
}

// gone reports whether the process identified is confirmed gone: no such process, a zombie, or another process on its
// PID. an error means it could not be inspected, which establishes neither.
func (p process) gone() (bool, error) {
	started, _, err := statFields(p.pid)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return started != p.started, nil
}

// children returns the PIDs of a process's children, across all of its threads
func children(pid int) ([]int, error) {
	files, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("'/proc/%d/task/*/children' lists nothing; the process is gone or the kernel does not list children", pid)
	}
	var out []int
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue // a thread that ended
		}
		for _, field := range strings.Fields(string(data)) {
			if n, err := strconv.Atoi(field); err == nil && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// findWorker returns the agent's child whose command line is a public share worker for token
func findWorker(agentPID int, token string) (process, []string, error) {
	pids, err := children(agentPID)
	if err != nil {
		return process{}, nil, err
	}
	for _, pid := range pids {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		i := slices.Index(args, "--share-token")
		if len(args) > 3 && args[1] == "share" && args[2] == "public" && slices.Contains(args, "--subordinate") && i > 0 && i+1 < len(args) && args[i+1] == token {
			p, err := identify(pid)
			if err != nil {
				return process{}, nil, fmt.Errorf("the worker '%d' for '%v': %v", pid, token, err)
			}
			if p.ppid != agentPID {
				return process{}, nil, fmt.Errorf("the worker '%d' for '%v' is the child of '%d', not of the agent '%d'", pid, token, p.ppid, agentPID)
			}
			return p, args, nil
		}
	}
	return process{}, nil, fmt.Errorf("none of the agent's %d children is the public share worker for '%v'", len(pids), token)
}

// observation is what watch saw of a process
type observation struct {
	after time.Duration // when it was first confirmed gone, from the watch's start; negative if it never was
	err   error         // why it could not be inspected, when it was never confirmed gone and the last look failed
}

// watch polls p from now until stop is closed, and returns a channel that gives what it saw. only a confirmed
// disappearance counts; a failure to inspect p is reported, never taken as its exit.
func watch(p process, start time.Time, stop <-chan struct{}) <-chan observation {
	out := make(chan observation, 1)
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			gone, err := p.gone()
			if gone {
				out <- observation{after: time.Since(start)}
				return
			}
			select {
			case <-stop:
				if gone, err = p.gone(); gone {
					out <- observation{after: time.Since(start)}
				} else {
					out <- observation{after: -1, err: err}
				}
				return
			case <-ticker.C:
			}
		}
	}()
	return out
}

// child is a long-running zrok2 of the scenario's: a local share or the agent
type child struct {
	name string
	cmd  *exec.Cmd
	out  *lockedBuffer
	done chan struct{}
}

// startChild starts binary with args in dir, with env as its whole environment; it is killed if the test process dies
func startChild(name, binary, dir string, env []string, args ...string) (*child, error) {
	ch := &child{name: name, out: &lockedBuffer{}, done: make(chan struct{})}
	ch.cmd = exec.Command(binary, args...)
	ch.cmd.Env = env
	ch.cmd.Dir = dir
	ch.cmd.Stdout = ch.out
	ch.cmd.Stderr = ch.out
	ch.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := ch.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = ch.cmd.Wait()
		close(ch.done)
	}()
	return ch, nil
}

func (ch *child) exited() bool {
	select {
	case <-ch.done:
		return true
	default:
		return false
	}
}

// stop sends the child SIGINT, which it alone receives, and waits for it; it is killed if it does not exit within
// bound. it reports how the child stopped, whether that was cleanly (status 0 after SIGINT), and how long it took.
func (ch *child) stop(bound time.Duration) (string, bool, time.Duration) {
	if ch.exited() {
		return fmt.Sprintf("had already exited (%v)", ch.cmd.ProcessState), false, 0
	}
	start := time.Now()
	_ = ch.cmd.Process.Signal(syscall.SIGINT)
	select {
	case <-ch.done:
		took := time.Since(start)
		return fmt.Sprintf("exited with status %d after SIGINT", ch.cmd.ProcessState.ExitCode()), ch.cmd.ProcessState.ExitCode() == 0, took
	case <-time.After(bound):
		_ = ch.cmd.Process.Kill()
		<-ch.done
		return fmt.Sprintf("did not exit within %v of SIGINT and was killed", bound), false, time.Since(start)
	}
}

func (ch *child) tail(n int) string { return lastLines(ch.out.String(), n) }
