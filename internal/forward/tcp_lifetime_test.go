package forward

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/shuichang/relaydeck/internal/config"
)

// Use a real relay with a single slot. The target deliberately stays open
// after EOF, as an application that never finishes its response might do.
func lifetimeRelay(t *testing.T, idle time.Duration) (*runtime, *net.TCPConn, *net.TCPConn) {
	t.Helper()
	target, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { target.Close() })
	listen, err := parseListen(freeTCPAddress(t))
	if err != nil {
		t.Fatal(err)
	}
	addr := target.Addr().(*net.TCPAddr).AddrPort()
	rt, err := prepareRuntime(compiledRule{
		rule: config.Rule{Network: "tcp", Enabled: true}, listen: listen,
		target: targetAddress{addr: addr.Addr().Unmap(), port: addr.Port()}, maxConns: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.close)
	rt.tcp.halfCloseIdle = idle
	rt.start()
	client := dialTCP(t, listen.canonical)
	t.Cleanup(func() { client.Close() })
	_ = target.SetDeadline(time.Now().Add(3 * time.Second))
	peer, err := target.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
	return rt, client, peer
}

func TestSilentHalfCloseReleasesSlot(t *testing.T) {
	rt, client, target := lifetimeRelay(t, 100*time.Millisecond)
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("target expected FIN, got %v", err)
	}
	waitFor(t, time.Second, "silent half-close to release only slot", func() bool {
		return rt.activeConnections.Load() == 0
	})
	var s Snapshot
	rt.fillSnapshot(&s)
	if s.TCPHalfClosed != 0 || s.TCPHalfCloseExpired != 1 || s.TCPStreamErrors != 0 || s.Error != "" {
		t.Fatalf("unexpected cleanup metrics: %+v", s)
	}
}

func TestTCPResetIdentifiesSocketWithoutFaultingRule(t *testing.T) {
	for _, side := range []string{"client", "target"} {
		t.Run(side, func(t *testing.T) {
			rt, client, peer := lifetimeRelay(t, time.Second)
			conn := client
			if side == "target" {
				conn = peer
			}
			if err := conn.SetLinger(0); err != nil {
				t.Fatal(err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 2*time.Second, "TCP reset cleanup", func() bool {
				return rt.activeConnections.Load() == 0
			})
			var s Snapshot
			rt.fillSnapshot(&s)
			if s.TCPStreamErrors != 1 || s.LastTCPStreamSide != side || s.LastTCPStreamAt == "" ||
				s.Error != "" || s.LastError != "" || !s.Running {
				t.Fatalf("reset attributed incorrectly: %+v", s)
			}
		})
	}
}

func TestHalfClosePreservesIdleDuplexAndActiveStream(t *testing.T) {
	const idle = 300 * time.Millisecond
	_, client, peer := lifetimeRelay(t, idle)
	time.Sleep(2 * idle)
	if err := peer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("client expected FIN, got %v", err)
	}
	for i := byte(0); i < 8; i++ {
		time.Sleep(idle / 3)
		if _, err := client.Write([]byte{i}); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != i {
			t.Fatalf("chunk %d = %d, %v", i, b[0], err)
		}
	}
}
