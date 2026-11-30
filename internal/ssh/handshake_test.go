package ssh_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/ssh"
)

// Starts a TCP server that accepts connections but never speaks SSH, like a
// host whose sshd is stuck. Returns its port.
func startStalledServer(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mutex sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mutex.Lock()
			conns = append(conns, conn)
			mutex.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		mutex.Lock()
		defer mutex.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	return listener.Addr().(*net.TCPAddr).Port
}

func dialStalled(t *testing.T, ctx context.Context) (time.Duration, error) {
	t.Helper()
	_, keys := startTestSSHServer(t)
	port := startStalledServer(t)

	result := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := ssh.NewDialer().Dial(ctx, ssh.DialConfig{
			Address:        "127.0.0.1",
			Port:           port,
			User:           "testuser",
			PrivateKeyFile: keys.privateKeyFile,
			KnownHostsFile: keys.knownHostsFile,
		})
		result <- err
	}()
	select {
	case err := <-result:
		return time.Since(start), err
	case <-time.After(5 * time.Second):
		t.Fatal("Dial hung on a server that never completes the SSH handshake")
		return 0, nil
	}
}

func TestDial_StalledHandshakeHonoursContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	elapsed, err := dialStalled(t, ctx)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) && elapsed > 2*time.Second {
		t.Errorf("dial took %s, err = %v", elapsed, err)
	}
}

func TestDial_StalledHandshakeHonoursCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := dialStalled(t, ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// Deploy contexts have no deadline unless DEEPLO_DEPLOY_TIMEOUT is set, so the
// handshake needs its own bound.
func TestDial_StalledHandshakeTimesOutWithoutDeadline(t *testing.T) {
	t.Cleanup(ssh.SetHandshakeTimeout(200 * time.Millisecond))

	if _, err := dialStalled(t, context.Background()); err == nil {
		t.Fatal("expected a handshake timeout error")
	}
}

// The handshake deadline must be cleared, or a later long command would fail.
func TestDial_ClearsHandshakeDeadline(t *testing.T) {
	t.Cleanup(ssh.SetHandshakeTimeout(300 * time.Millisecond))

	server, keys := startTestSSHServer(t)
	conn, err := ssh.NewDialer().Dial(context.Background(), ssh.DialConfig{
		Address:        "127.0.0.1",
		Port:           server.port(),
		User:           "testuser",
		PrivateKeyFile: keys.privateKeyFile,
		KnownHostsFile: keys.knownHostsFile,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	if _, _, err := conn.Run(context.Background(), "sleep 0.6 && echo done"); err != nil {
		t.Fatalf("command outliving the handshake timeout failed: %v", err)
	}
}
