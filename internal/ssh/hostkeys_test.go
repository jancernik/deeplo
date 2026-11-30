package ssh_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jancernik/deeplo/internal/ssh"
)

func dialWith(t *testing.T, port int, privateKeyFile, knownHostsFile, policy string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := ssh.NewDialer().Dial(ctx, ssh.DialConfig{
		Address:        "127.0.0.1",
		Port:           port,
		User:           "testuser",
		PrivateKeyFile: privateKeyFile,
		KnownHostsFile: knownHostsFile,
		HostKeyPolicy:  policy,
	})
	if err == nil {
		_ = conn.Close()
	}
	return err
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// accept-new trusts an unknown host once, records its key, and verifies
// against that key afterwards.
func TestAcceptNew_RecordsUnknownHostOnFirstContact(t *testing.T) {
	server, keys := startTestSSHServer(t)
	knownHosts := filepath.Join(t.TempDir(), "nested", "known_hosts")

	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "accept-new"); err != nil {
		t.Fatalf("first contact: %v", err)
	}
	info, err := os.Stat(knownHosts)
	if err != nil {
		t.Fatalf("known_hosts not created: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("known_hosts mode = %v, want 0600", info.Mode().Perm())
	}
	recorded := readFile(t, knownHosts)
	if !strings.HasPrefix(recorded, "[127.0.0.1]:"+strconv.Itoa(server.port())+" ") {
		t.Fatalf("known_hosts = %q", recorded)
	}

	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "accept-new"); err != nil {
		t.Fatalf("second contact: %v", err)
	}
	if again := readFile(t, knownHosts); again != recorded {
		t.Errorf("a known host must not be recorded again:\n%s", again)
	}
	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "strict"); err != nil {
		t.Errorf("strict must accept the recorded key: %v", err)
	}
}

// A changed host key is refused under accept-new and must not be recorded,
// or the next connection would silently trust it.
func TestAcceptNew_RefusesChangedKeyWithoutRecordingIt(t *testing.T) {
	server, keys := startTestSSHServer(t)
	knownHosts := server.wrongKnownHostsFile(t)
	before := readFile(t, knownHosts)

	err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "accept-new")
	if err == nil || !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("err = %v, want host key mismatch", err)
	}
	if after := readFile(t, knownHosts); after != before {
		t.Errorf("known_hosts changed after a mismatch:\n%s", after)
	}
	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "accept-new"); err == nil {
		t.Error("the changed key was trusted on retry")
	}
}

func TestStrict_RefusesUnknownHost(t *testing.T) {
	server, keys := startTestSSHServer(t)
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")

	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "strict"); err == nil {
		t.Fatal("strict accepted a host missing from known_hosts")
	}
	if content := readFile(t, knownHosts); content != "" {
		t.Errorf("strict must not record keys, got %q", content)
	}
	if err := dialWith(t, server.port(), keys.privateKeyFile, "", "strict"); err == nil ||
		!strings.Contains(err.Error(), "requires a known_hosts file") {
		t.Errorf("strict without a known_hosts path: %v", err)
	}
}

// Parallel first contacts, as during a refresh, all succeed and leave a
// known_hosts file that still parses.
func TestAcceptNew_ConcurrentFirstContacts(t *testing.T) {
	server, keys := startTestSSHServer(t)
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")

	var waitGroup sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		waitGroup.Go(func() { errs <- dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "accept-new") })
	}
	waitGroup.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("dial: %v", err)
		}
	}
	if _, err := knownhosts.New(knownHosts); err != nil {
		t.Fatalf("known_hosts no longer parses: %v", err)
	}
	if err := dialWith(t, server.port(), keys.privateKeyFile, knownHosts, "strict"); err != nil {
		t.Errorf("recorded key not accepted by strict: %v", err)
	}
}
