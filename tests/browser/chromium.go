//go:build linux

package browser

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	callTimeout  = 30 * time.Second
	closeTimeout = 10 * time.Second
	outputLimit  = 64 << 10
)

// Options is what a browser is launched with
type Options struct {
	// Executable is the Chromium to run
	Executable string
	// Certutil is NSS's certutil, which puts the authority in the home's certificate store
	Certutil string
	// Authority, when not nil, is the one trust anchor the test adds
	Authority *Authority
	// Hosts are the names the browser resolves, each to loopback; it resolves no other
	Hosts []string
	// Dir holds the browser's disposable home, profile and downloads; it must exist, and its owner removes it, as
	// testing removes a t.TempDir(). the browser does not.
	Dir string
}

// Browser is a headless Chromium of the test's own, in its own process group, driven over the DevTools pipe
type Browser struct {
	cmd     *exec.Cmd
	conn    *conn
	dir     string
	output  *tail
	exited  chan struct{}
	product string
}

// Launch starts a browser with a fresh profile and a disposable home. its environment is that home, PATH and LANG
// alone, so nothing of the caller's reaches it. the browser keeps its own sandbox: Launch adds no flag that disables
// it, and a browser that cannot start sandboxed fails to launch.
func Launch(o Options) (*Browser, error) {
	if o.Executable == "" {
		return nil, errors.New("no browser executable given")
	}
	if info, err := os.Stat(o.Executable); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("the browser '%v' is not an executable file", o.Executable)
	}
	home := filepath.Join(o.Dir, "home")
	profile := filepath.Join(o.Dir, "profile")
	for _, d := range []string{filepath.Join(home, ".pki", "nssdb"), filepath.Join(home, "tmp"), profile, filepath.Join(o.Dir, "downloads")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "TMPDIR=" + filepath.Join(home, "tmp"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "XDG_CACHE_HOME=" + filepath.Join(home, ".cache")}
	if o.Authority != nil {
		if err := trust(o.Certutil, home, env, o.Authority); err != nil {
			return nil, err
		}
	}

	rules := []string{}
	for _, h := range o.Hosts {
		rules = append(rules, "MAP "+h+" 127.0.0.1")
	}
	rules = append(rules, "MAP * ~NOTFOUND", "EXCLUDE 127.0.0.1")
	args := []string{
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check",
		"--hide-scrollbars", "--mute-audio", "--disable-background-networking", "--disable-component-update",
		"--disable-sync", "--disable-extensions", "--disable-default-apps", "--password-store=basic",
		"--host-resolver-rules=" + strings.Join(rules, ", "), "about:blank",
	}
	toBrowser, commands, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	events, fromBrowser, err := os.Pipe()
	if err != nil {
		_ = toBrowser.Close()
		_ = commands.Close()
		return nil, err
	}
	b := &Browser{dir: o.Dir, output: &tail{limit: outputLimit}, exited: make(chan struct{})}
	b.cmd = exec.Command(o.Executable, args...)
	b.cmd.Env = env
	b.cmd.Dir = home
	b.cmd.Stdout = b.output
	b.cmd.Stderr = b.output
	// the browser reads commands on its fd 3 and writes on its fd 4
	b.cmd.ExtraFiles = []*os.File{toBrowser, fromBrowser}
	b.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	err = b.cmd.Start()
	_ = toBrowser.Close()
	_ = fromBrowser.Close()
	if err != nil {
		_ = commands.Close()
		_ = events.Close()
		return nil, fmt.Errorf("starting the browser '%v': %v", o.Executable, err)
	}
	go func() {
		_ = b.cmd.Wait()
		close(b.exited)
	}()
	b.conn = newConn(commands, events)
	var version struct {
		Product string `json:"product"`
	}
	if err := b.conn.call("Browser.getVersion", nil, "", &version); err != nil {
		_, _ = b.Close()
		return nil, fmt.Errorf("the browser did not answer: %v; its output: %v", err, b.Output())
	}
	b.product = version.Product
	return b, nil
}

// trust creates the home's NSS database and adds the authority to it as a trust anchor for servers
func trust(certutil, home string, env []string, a *Authority) error {
	if certutil == "" {
		return errors.New("no certutil given, which a browser trusting an authority needs")
	}
	pemFile := filepath.Join(home, "authority.pem")
	if err := os.WriteFile(pemFile, a.PEM(), 0o600); err != nil {
		return err
	}
	db := "sql:" + filepath.Join(home, ".pki", "nssdb")
	for _, args := range [][]string{
		{"-N", "-d", db, "--empty-password"},
		{"-A", "-d", db, "-n", a.Name, "-t", "C,,", "-i", pemFile},
	} {
		cmd := exec.Command(certutil, args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("'%v %v' failed: %v: %v", certutil, args[0], err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Product returns the browser's name and version, as it reports them
func (b *Browser) Product() string { return b.product }

// PID returns the browser's process ID, which is also its process group's
func (b *Browser) PID() int { return b.cmd.Process.Pid }

// Output returns the end of what the browser wrote to its standard output and error
func (b *Browser) Output() string { return b.output.String() }

// Close asks the browser to close, waits for it, and makes sure that nothing of its process group remains; it
// signals that group alone, which the browser started. it says how the browser stopped, and fails if any of its
// processes remain. it leaves Options.Dir to its owner.
func (b *Browser) Close() (string, error) {
	how := "closed when asked"
	_ = b.conn.callTimeout("Browser.close", nil, "", nil, 5*time.Second)
	select {
	case <-b.exited:
	case <-time.After(closeTimeout):
		how = "killed, after it did not close when asked"
		_ = syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL)
		<-b.exited
	}
	b.conn.close()
	// the browser's helpers are in its process group; none may outlive it
	deadline := time.Now().Add(closeTimeout)
	// a member it may not signal, such as a sandbox helper, still remains: only ESRCH says that none does
	for !errors.Is(syscall.Kill(-b.cmd.Process.Pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL)
			return how, fmt.Errorf("processes of the browser's group '%d' remained after it stopped, and were killed", b.cmd.Process.Pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return how, nil
}

// tail keeps the last limit bytes written to it
type tail struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// conn is the DevTools pipe: JSON messages, each ended by a NUL
type conn struct {
	w       *os.File
	r       *os.File
	wmu     sync.Mutex
	mu      sync.Mutex
	next    int64
	pending map[int64]chan message
	subs    map[int]func(message)
	nextSub int
	done    chan struct{}
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func newConn(w, r *os.File) *conn {
	c := &conn{w: w, r: r, pending: map[int64]chan message{}, subs: map[int]func(message){}, done: make(chan struct{})}
	go c.read()
	return c
}

func (c *conn) read() {
	defer close(c.done)
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := c.r.Read(chunk)
		buf.Write(chunk[:n])
		for {
			i := bytes.IndexByte(buf.Bytes(), 0)
			if i < 0 {
				break
			}
			var m message
			if json.Unmarshal(buf.Next(i + 1)[:i], &m) == nil {
				c.dispatch(m)
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *conn) dispatch(m message) {
	c.mu.Lock()
	if m.ID != 0 {
		ch := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
		return
	}
	subs := make([]func(message), 0, len(c.subs))
	for _, f := range c.subs {
		subs = append(subs, f)
	}
	c.mu.Unlock()
	for _, f := range subs {
		f(m)
	}
}

func (c *conn) subscribe(f func(message)) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSub++
	id := c.nextSub
	c.subs[id] = f
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.subs, id)
	}
}

func (c *conn) call(method string, params any, session string, result any) error {
	return c.callTimeout(method, params, session, result, callTimeout)
}

func (c *conn) callTimeout(method string, params any, session string, result any, timeout time.Duration) error {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan message, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if params == nil {
		raw = nil
	}
	data, err := json.Marshal(message{ID: id, Method: method, Params: raw, SessionID: session})
	if err != nil {
		return err
	}
	c.wmu.Lock()
	_, err = c.w.Write(append(data, 0))
	c.wmu.Unlock()
	if err != nil {
		return fmt.Errorf("'%v': %v", method, err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf("'%v': %v", method, m.Error.Message)
		}
		if result != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("'%v': the browser closed its pipe", method)
	case <-time.After(timeout):
		return fmt.Errorf("'%v': no answer within %v", method, timeout)
	}
}

func (c *conn) close() {
	_ = c.w.Close()
	_ = c.r.Close()
}
