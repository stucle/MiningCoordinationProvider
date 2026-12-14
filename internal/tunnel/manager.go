// Package tunnel owns the ssh port forwards. It only ever stops processes it
// spawned itself.
package tunnel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mysql-access/internal/config"
)

const maxStderrBytes = 4096

// tailBuffer keeps the LAST maxStderrBytes: ssh is verbose, and the failure is
// at the end.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - maxStderrBytes; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

// lineLogger copies ssh stderr into the tunnel log, one record per line. It is
// written by the single goroutine that os/exec starts for stderr.
type lineLogger struct {
	log     *slog.Logger
	alias   string
	pending []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.pending = append(l.pending, p...)
	for {
		i := bytes.IndexByte(l.pending, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(l.pending[:i])); line != "" {
			l.log.Info("ssh", "alias", l.alias, "line", line)
		}
		l.pending = l.pending[i+1:]
	}
	if len(l.pending) > maxStderrBytes {
		l.pending = l.pending[:0]
	}
	return len(p), nil
}

// owned is an ssh process started by this server.
type owned struct {
	cmd       *exec.Cmd
	startedAt time.Time
	localPort int
	done      chan struct{} // closed when ssh exits
	stderr    *tailBuffer
}

// alive reports whether ssh is still running.
func (t *owned) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// Manager owns at most one ssh child per alias.
type Manager struct {
	SSHBin string

	log      *slog.Logger
	specs    map[string]*config.Tunnel
	reserved map[int]bool // fixed local ports, never handed out as free

	ensureMu sync.Mutex // serialises spawning
	mu       sync.Mutex // guards the fields below
	owned    map[string]*owned
	lastErr  map[string]string
	hooks    []func(alias string)
	closed   bool
}

// NewManager prepares a manager for every alias that has a tunnel.
func NewManager(cfg *config.Config, log *slog.Logger) *Manager {
	m := &Manager{
		SSHBin:   "ssh",
		log:      log,
		specs:    map[string]*config.Tunnel{},
		reserved: map[int]bool{},
		owned:    map[string]*owned{},
		lastErr:  map[string]string{},
	}
	for name, a := range cfg.Aliases {
		if a.Tunnel == nil {
			continue
		}
		m.specs[name] = a.Tunnel
		if a.Tunnel.LocalPort != 0 {
			m.reserved[a.Tunnel.LocalPort] = true
		}
	}
	return m
}

// OnDrop registers a callback run before Drop stops a tunnel.
func (m *Manager) OnDrop(f func(alias string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks = append(m.hooks, f)
}

// PortReachable reports whether something accepts TCP on the local port.
func PortReachable(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// sshArgs builds the ssh command line. Every option is explicit so that the
// user's ssh config cannot turn the forward into a shared or interactive one.
func sshArgs(t *config.Tunnel, localPort int) []string {
	args := []string{
		"-F", t.SSHConfig, "-N",
		"-L", "127.0.0.1:" + strconv.Itoa(localPort) + ":" + net.JoinHostPort(t.RemoteHost, strconv.Itoa(t.RemotePort)),
	}
	if t.SSHUser != "" {
		args = append(args, "-l", t.SSHUser)
	}
	if t.IdentityPath != "" {
		args = append(args, "-i", t.IdentityPath, "-o", "IdentitiesOnly=yes")
	}
	return append(args,
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "LogLevel=VERBOSE",
		t.SSHHost,
	)
}

// get returns the running tunnel of alias, or nil.
func (m *Manager) get(alias string) *owned {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.owned[alias]; t != nil && t.alive() {
		return t
	}
	return nil
}

// Port returns the local port of the tunnel this process owns for alias.
func (m *Manager) Port(alias string) (int, bool) {
	if t := m.get(alias); t != nil {
		return t.localPort, true
	}
	return 0, false
}

// Holder returns the alias whose owned tunnel listens on port, or "".
func (m *Manager) Holder(port int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for alias, t := range m.owned {
		if t.localPort == port && t.alive() {
			return alias
		}
	}
	return ""
}

// Stderr returns what ssh last reported for alias's owned tunnel.
func (m *Manager) Stderr(alias string) string {
	if t := m.get(alias); t != nil {
		return t.stderr.String()
	}
	return ""
}

// freePort picks an unused local port that no alias has reserved.
func (m *Manager) freePort() (int, error) {
	for range 20 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if !m.reserved[port] {
			return port, nil
		}
	}
	return 0, errors.New("no free local port found")
}

// Open returns the owned tunnel's port, starting one if needed. It uses the
// configured port when nothing listens there, and a free port otherwise or when
// forceFree is set. spawned is true when this call started ssh.
func (m *Manager) Open(alias string, forceFree bool) (port int, spawned bool, err error) {
	m.ensureMu.Lock()
	defer m.ensureMu.Unlock()

	spec := m.specs[alias]
	if spec == nil {
		return 0, false, fmt.Errorf("alias %q has no tunnel", alias)
	}
	if t := m.get(alias); t != nil {
		return t.localPort, false, nil
	}
	port = spec.LocalPort
	if forceFree || port == 0 || m.Holder(port) != "" || PortReachable(port) {
		if port, err = m.freePort(); err != nil {
			return 0, false, err
		}
	}
	if err := m.spawn(alias, spec, port); err != nil {
		m.mu.Lock()
		m.lastErr[alias] = err.Error()
		m.mu.Unlock()
		return 0, false, err
	}
	return port, true, nil
}

// spawn starts ssh and waits until the local port accepts connections.
func (m *Manager) spawn(alias string, spec *config.Tunnel, port int) error {
	cmd := exec.Command(m.SSHBin, sshArgs(spec, port)...)
	stderr := &tailBuffer{}
	cmd.Stderr = io.MultiWriter(stderr, &lineLogger{log: m.log, alias: alias})
	cmd.WaitDelay = 2 * time.Second
	t := &owned{cmd: cmd, localPort: port, done: make(chan struct{}), stderr: stderr}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("shutting down")
	}
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		m.log.Error("tunnel", "alias", alias, "event", "start failed", "error", err)
		return fmt.Errorf("failed to start ssh: %w", err)
	}
	t.startedAt = time.Now()
	m.owned[alias] = t
	m.mu.Unlock()
	m.log.Info("tunnel", "alias", alias, "event", "spawn", "pid", cmd.Process.Pid, "host", spec.SSHHost, "local_port", port)

	go func() {
		err := cmd.Wait()
		close(t.done)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.owned[alias] == t {
			delete(m.owned, alias)
			m.lastErr[alias] = "ssh exited: " + stderr.String()
			m.log.Error("tunnel", "alias", alias, "event", "exit", "pid", cmd.Process.Pid, "error", err)
		}
	}()

	deadline := time.Now().Add(spec.Timeout)
	for time.Now().Before(deadline) {
		if !t.alive() {
			m.log.Error("tunnel", "alias", alias, "event", "not ready", "error", "ssh exited")
			return fmt.Errorf("ssh exited before the tunnel was ready: %s", stderr.String())
		}
		if PortReachable(port) {
			m.mu.Lock()
			delete(m.lastErr, alias)
			m.mu.Unlock()
			m.log.Info("tunnel", "alias", alias, "event", "ready", "local_port", port)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	m.Discard(alias)
	m.log.Error("tunnel", "alias", alias, "event", "not ready", "error", "timeout")
	return fmt.Errorf("tunnel not ready after %s; ssh stderr: %s", spec.Timeout, stderr.String())
}

// Drop runs the OnDrop hooks, then stops the owned tunnel.
func (m *Manager) Drop(alias string) bool {
	if m.get(alias) == nil {
		return false
	}
	m.mu.Lock()
	hooks := m.hooks
	m.mu.Unlock()
	for _, f := range hooks {
		f(alias)
	}
	return m.Discard(alias)
}

// Discard stops the owned tunnel without running hooks.
func (m *Manager) Discard(alias string) bool {
	m.mu.Lock()
	t := m.owned[alias]
	delete(m.owned, alias)
	m.mu.Unlock()
	if t == nil || !t.alive() {
		return false
	}
	_ = t.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-t.done:
	case <-time.After(3 * time.Second):
		_ = t.cmd.Process.Kill()
		<-t.done
	}
	m.log.Info("tunnel", "alias", alias, "event", "close", "pid", t.cmd.Process.Pid)
	return true
}

// Shutdown stops every owned tunnel and refuses further spawns.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	aliases := make([]string, 0, len(m.owned))
	for a := range m.owned {
		aliases = append(aliases, a)
	}
	m.mu.Unlock()
	for _, a := range aliases {
		m.Discard(a)
	}
}

// State reports "direct", "open" (owned), "external" (the configured port is
// served by someone else) or "closed".
func (m *Manager) State(alias string) string {
	spec := m.specs[alias]
	switch {
	case spec == nil:
		return "direct"
	case m.get(alias) != nil:
		return "open"
	case spec.LocalPort != 0 && m.Holder(spec.LocalPort) == "" && PortReachable(spec.LocalPort):
		return "external"
	default:
		return "closed"
	}
}

// Info describes one alias's tunnel.
func (m *Manager) Info(alias string) map[string]any {
	spec := m.specs[alias]
	info := map[string]any{"alias": alias, "state": m.State(alias), "owned": false}
	if spec == nil {
		return info
	}
	info["ssh_host"] = spec.SSHHost
	info["remote"] = net.JoinHostPort(spec.RemoteHost, strconv.Itoa(spec.RemotePort))
	port := spec.LocalPort
	if t := m.get(alias); t != nil {
		port = t.localPort
		info["owned"] = true
		info["pid"] = t.cmd.Process.Pid
		info["uptime"] = time.Since(t.startedAt).Round(time.Second).String()
	}
	if port != 0 {
		info["local_port"] = port
		info["port_reachable"] = PortReachable(port)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.lastErr[alias]; e != "" {
		info["last_error"] = e
	}
	return info
}
