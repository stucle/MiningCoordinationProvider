package tunnel

import (
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"mysql-access/internal/config"
	"mysql-access/internal/logx"
)

// TestMain doubles as a fake ssh: with FAKE_SSH set, the test binary listens on
// the -L local port ("listen") or fails like a refused login ("fail").
func TestMain(m *testing.M) {
	switch os.Getenv("FAKE_SSH") {
	case "fail":
		fmt.Fprintln(os.Stderr, "Permission denied (publickey).")
		os.Exit(255)
	case "listen":
		parts := strings.Split(os.Args[slices.Index(os.Args, "-L")+1], ":")
		l, err := net.Listen("tcp", parts[0]+":"+parts[1])
		if err != nil {
			os.Exit(255)
		}
		for {
			c, err := l.Accept()
			if err != nil {
				os.Exit(0)
			}
			c.Close()
		}
	}
	os.Exit(m.Run())
}

func spec(localPort int) *config.Tunnel {
	return &config.Tunnel{
		SSHHost: "h", SSHConfig: "/dev/null", LocalPort: localPort,
		RemoteHost: "127.0.0.1", RemotePort: 3306, Timeout: 5 * time.Second,
	}
}

func fakeManager(t *testing.T, mode string, specs map[string]*config.Tunnel) *Manager {
	t.Helper()
	t.Setenv("FAKE_SSH", mode)
	cfg := &config.Config{Aliases: map[string]*config.Alias{}}
	for name, s := range specs {
		cfg.Aliases[name] = &config.Alias{Name: name, Tunnel: s}
	}
	m := NewManager(cfg, logx.New(io.Discard, config.ModuleTunnel))
	m.SSHBin = os.Args[0]
	t.Cleanup(m.Shutdown)
	return m
}

func TestSSHArgs(t *testing.T) {
	s := spec(0)
	args := strings.Join(sshArgs(s, 40000), " ")
	if !strings.Contains(args, "-L 127.0.0.1:40000:127.0.0.1:3306") || strings.Contains(args, "-i ") {
		t.Errorf("unexpected args: %s", args)
	}
	s.IdentityPath, s.RemoteHost, s.SSHUser = "/k/id.pem", "::1", "deploy"
	args = strings.Join(sshArgs(s, 40000), " ")
	for _, want := range []string{"-l deploy", "-i /k/id.pem", "IdentitiesOnly=yes", "40000:[::1]:3306", "ControlMaster=no"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in: %s", want, args)
		}
	}
}

func TestSpawnReuseRespawnAndShutdown(t *testing.T) {
	m := fakeManager(t, "listen", map[string]*config.Tunnel{"dev": spec(0), "uat": spec(0)})

	port, spawned, err := m.Open("dev", false)
	if err != nil || !spawned {
		t.Fatalf("spawn: spawned=%v err=%v", spawned, err)
	}
	if again, spawned, err := m.Open("dev", false); err != nil || spawned || again != port {
		t.Errorf("reuse: port=%d spawned=%v err=%v", again, spawned, err)
	}
	other, _, err := m.Open("uat", false)
	if err != nil || other == port || m.Holder(other) != "uat" {
		t.Fatalf("second alias: port=%d first=%d err=%v", other, port, err)
	}

	first := m.get("dev")
	_ = first.cmd.Process.Kill()
	<-first.done
	if _, spawned, err := m.Open("dev", false); err != nil || !spawned {
		t.Errorf("respawn: spawned=%v err=%v", spawned, err)
	}

	second := m.get("uat")
	m.Shutdown()
	if second.alive() {
		t.Error("shutdown left a tunnel running")
	}
	if _, _, err := m.Open("dev", false); err == nil {
		t.Error("spawn allowed after shutdown")
	}
}

func TestSSHFailureReportsStderr(t *testing.T) {
	m := fakeManager(t, "fail", map[string]*config.Tunnel{"dev": spec(0)})
	if _, _, err := m.Open("dev", false); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("got %v", err)
	}
}

func TestBusyPortIsNeverClosed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	busy := l.Addr().(*net.TCPAddr).Port
	m := fakeManager(t, "listen", map[string]*config.Tunnel{"dev": spec(busy)})

	if got := m.State("dev"); got != "external" {
		t.Errorf("state = %s", got)
	}
	if m.Drop("dev") {
		t.Error("dropped a tunnel this process does not own")
	}
	port, spawned, err := m.Open("dev", false)
	if err != nil || !spawned || port == busy {
		t.Errorf("busy port: port=%d spawned=%v err=%v", port, spawned, err)
	}
	if !m.Drop("dev") || !PortReachable(busy) {
		t.Error("external listener is gone or own tunnel was not dropped")
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	b := &tailBuffer{}
	fmt.Fprint(b, strings.Repeat("x", maxStderrBytes), "the failure")
	if got := b.String(); !strings.HasSuffix(got, "the failure") || len(got) != maxStderrBytes {
		t.Errorf("len=%d", len(got))
	}
}
