package api

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Start must replace a stale socket left by a crash, restrict access to the
// owner and group, and Shutdown must remove the socket.
func TestServer_StartAndShutdown(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "run", "deeplo.sock")
	if err := os.MkdirAll(filepath.Dir(socketPath), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(socketPath, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}

	server := New(Config{
		SocketPath: socketPath,
		StartedAt:  time.Now(),
		Version:    "1.2.3",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	info, err := os.Stat(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0660 {
		t.Errorf("socket mode = %v, want a 0660 socket", info.Mode())
	}

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}}
	resp, err := client.Get("http://deeplo/api/v1/health")
	if err != nil {
		t.Fatalf("health over socket: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("health status = %d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Errorf("socket still present after Shutdown: %v", err)
	}
}
