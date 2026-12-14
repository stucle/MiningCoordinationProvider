package mysqlgate

import (
	"database/sql"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"mysql-access/internal/config"
)

// TestMain doubles as a fake ssh that listens on the -L local port and drops
// every connection.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_SSH") == "listen" {
		parts := strings.Split(os.Args[slices.Index(os.Args, "-L")+1], ":")
		l, err := net.Listen("tcp", parts[0]+":"+parts[1])
		if err != nil {
			os.Exit(255)
		}
		dropAll(l)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func dropAll(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Close()
	}
}

// acceptLogins speaks just enough of the MySQL protocol to accept any login.
func acceptLogins(l net.Listener) {
	greeting := []byte("\x0a8.0.0\x00\x01\x00\x00\x00abcdefgh\x00\x05\xa2\x21\x02\x00\x08\x00\x15" +
		"\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00ijklmnopqrst\x00mysql_native_password\x00")
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.Write(append([]byte{byte(len(greeting)), 0, 0, 0}, greeting...))
			header := make([]byte, 4)
			if _, err := io.ReadFull(c, header); err != nil {
				return
			}
			io.CopyN(io.Discard, c, int64(header[0])|int64(header[1])<<8)
			c.Write([]byte{7, 0, 0, 2, 0, 0, 0, 2, 0, 0, 0}) // OK
			io.Copy(io.Discard, c)
		}()
	}
}

func listen(t *testing.T, serve func(net.Listener)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go serve(l)
	return l.Addr().(*net.TCPAddr).Port
}

func tunnelled(name string, localPort int) *config.Alias {
	return &config.Alias{Name: name, User: "u", Tunnel: &config.Tunnel{
		SSHHost: "h", SSHConfig: "/dev/null", LocalPort: localPort,
		RemoteHost: "127.0.0.1", RemotePort: 3306, Timeout: 5 * time.Second,
	}}
}

func fakeSSHGate(t *testing.T, aliases ...*config.Alias) *Gate {
	t.Helper()
	t.Setenv("FAKE_SSH", "listen")
	g := gate(aliases...)
	g.tunnels.SSHBin = os.Args[0]
	t.Cleanup(g.tunnels.Shutdown)
	return g
}

func TestRouteUsesExternalPortWhenLoginWorks(t *testing.T) {
	port := listen(t, acceptLogins)
	a := tunnelled("dev", port)
	g := fakeSSHGate(t, a)

	rt, err := g.route(a)
	if err != nil || rt.Via != viaExternal || rt.LocalPort != port {
		t.Fatalf("route=%+v err=%v", rt, err)
	}
	if _, ok := g.tunnels.Port("dev"); ok {
		t.Error("opened a tunnel although the port answered")
	}
}

func TestRouteOpensNewPortWhenLoginFails(t *testing.T) {
	port := listen(t, dropAll)
	a := tunnelled("dev", port)
	rt, err := fakeSSHGate(t, a).route(a)
	if err != nil || rt.Via != viaTunnel || rt.LocalPort == port {
		t.Fatalf("route=%+v err=%v", rt, err)
	}
}

func TestRouteNeverUsesAnotherAliasTunnel(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	dev, uat := tunnelled("dev", port), tunnelled("uat", port)
	g := fakeSSHGate(t, dev, uat)

	first, err := g.route(dev)
	if err != nil || first.LocalPort != port {
		t.Fatalf("free port: route=%+v err=%v", first, err)
	}
	second, err := g.route(uat)
	if err != nil || second.Via != viaTunnel || second.LocalPort == port {
		t.Fatalf("held port: route=%+v err=%v", second, err)
	}
}

func TestShutdownLevels(t *testing.T) {
	a := tunnelled("dev", 0)
	g := fakeSSHGate(t, a)
	addPool := func() {
		connector, err := mysql.NewConnector(mysql.NewConfig())
		if err != nil {
			t.Fatal(err)
		}
		g.pools[poolKey("dev", "")] = pool{db: sql.OpenDB(connector)}
	}
	if _, _, err := g.tunnels.Open("dev", false); err != nil {
		t.Fatal(err)
	}

	addPool()
	if _, err := g.Call("db_close", nil); err != nil || len(g.pools) != 0 {
		t.Fatalf("level 3: pools=%d err=%v", len(g.pools), err)
	}
	if _, ok := g.tunnels.Port("dev"); !ok {
		t.Error("level 3 closed the tunnel")
	}

	addPool()
	if !g.tunnels.Drop("dev") || len(g.pools) != 0 {
		t.Errorf("level 2: pools=%s", fmt.Sprint(len(g.pools)))
	}
	if _, ok := g.tunnels.Port("dev"); ok {
		t.Error("level 2 left the tunnel open")
	}
}
