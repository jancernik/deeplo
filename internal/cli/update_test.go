package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancernik/deeplo/internal/api"
	"github.com/jancernik/deeplo/internal/build"
)

// TestUpdateRequiresNative verifies that "deeplo update" fails on non-native installs.
func TestUpdateRequiresNative(t *testing.T) {
	nativeErr := errors.New("not a native install")
	_, err := runManageCmd(t, []string{"update"}, nativeErr)
	if err == nil {
		t.Fatal("update: expected error on non-native install, got nil")
	}
}

// TestUpdateDockerUnsupportedMessage verifies the error text mentions the restriction.
func TestUpdateDockerUnsupportedMessage(t *testing.T) {
	nativeErr := errors.New("not a native install: systemctl not found")
	_, err := runManageCmd(t, []string{"update"}, nativeErr)
	if err == nil {
		t.Fatal("update: expected error on non-native install, got nil")
	}
	// errNotNative is returned by requireNative via checkNativeInstall.
	// The error should mention this is a systemd-only command.
	if !strings.Contains(errNotNative.Error(), "systemd") {
		t.Errorf("update: errNotNative should mention systemd, got: %q", errNotNative.Error())
	}
}

// TestUpdateVersionFlag verifies that "deeplo update --version v1.2.3" passes
// the version to the binary fetch without querying GitHub (fetchLatestVersion
// should not be called).
func TestUpdateVersionFlag(t *testing.T) {
	orig := checkNativeInstall
	t.Cleanup(func() { checkNativeInstall = orig })
	checkNativeInstall = func() error { return nil }

	origLatest := fetchLatestVersion
	t.Cleanup(func() { fetchLatestVersion = origLatest })
	fetchLatestVersion = func(context.Context) (string, error) {
		t.Error("update --version: fetchLatestVersion should not be called when version is explicit")
		return "", errors.New("should not be called")
	}

	origFetch := fetchBinary
	t.Cleanup(func() { fetchBinary = origFetch })
	var fetchedVersion string
	fetchBinary = func(_ io.Writer, version, dst string) error {
		fetchedVersion = version
		// Return an error to abort early - we only care that version was passed correctly.
		return errors.New("stop here")
	}

	root := &cobra.Command{Use: "deeplo", SilenceUsage: true, SilenceErrors: true}
	withAdminSocket(t, "/nonexistent.sock")
	root.AddCommand(UpdateCmd())
	root.SetArgs([]string{"update", "--version", "v1.2.3"})
	_ = root.Execute()

	if fetchedVersion != "v1.2.3" {
		t.Errorf("update --version: fetchBinary called with %q, want %q", fetchedVersion, "v1.2.3")
	}
}

// TestUpdateRefreshesCompletions verifies that a successful update regenerates
// shell completions with the freshly installed binary.
func TestUpdateRefreshesCompletions(t *testing.T) {
	overrideNative(t, nil)

	origFetch := fetchBinary
	t.Cleanup(func() { fetchBinary = origFetch })
	fetchBinary = func(io.Writer, string, string) error { return nil }

	origInstall := installBinaryTo
	t.Cleanup(func() { installBinaryTo = origInstall })
	installBinaryTo = func(string, string) error { return nil }

	origPriv := runSystemctlPrivileged
	t.Cleanup(func() { runSystemctlPrivileged = origPriv })
	runSystemctlPrivileged = func(...string) error { return nil }

	dir := t.TempDir()
	overrideShellCompletions(t, []shellCompletion{
		{shell: "bash", dir: dir, file: filepath.Join(dir, "deeplo")},
	})

	var refreshedWithBinary string
	stubGenerateCompletion(t, func(binPath, _ string) ([]byte, error) {
		refreshedWithBinary = binPath
		return []byte("script"), nil
	})
	stubInstallCompletionFile(t, func([]byte, string) error { return nil })

	var out strings.Builder
	root := &cobra.Command{Use: "deeplo", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	// Socket points nowhere, so the daemon reads as not running and no restart is attempted.
	withAdminSocket(t, "/nonexistent.sock")
	root.AddCommand(UpdateCmd())
	root.SetArgs([]string{"update", "--version", "v1.2.3"})
	if err := root.Execute(); err != nil {
		t.Fatalf("update: %v", err)
	}

	if refreshedWithBinary != filepath.Join(installDir, "deeplo") {
		t.Errorf("completions refreshed with %q, want the installed binary %q",
			refreshedWithBinary, filepath.Join(installDir, "deeplo"))
	}
	if !strings.Contains(out.String(), "Refreshed shell completions (bash)") {
		t.Errorf("update output missing completion refresh line, got: %q", out.String())
	}
}

// TestUpdateSkipsWhenAlreadyInstalled verifies that update is a no-op when the
// target version matches the running binary, and that --force overrides it.
func TestUpdateSkipsWhenAlreadyInstalled(t *testing.T) {
	overrideNative(t, nil)
	withAdminSocket(t, "/nonexistent.sock")

	origVersion := build.Version
	t.Cleanup(func() { build.Version = origVersion })
	build.Version = "1.2.3"

	origFetch := fetchBinary
	t.Cleanup(func() { fetchBinary = origFetch })
	var fetched bool
	fetchBinary = func(io.Writer, string, string) error {
		fetched = true
		return errors.New("stop here")
	}

	var out strings.Builder
	root := &cobra.Command{Use: "deeplo", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.AddCommand(UpdateCmd())
	root.SetArgs([]string{"update", "--version", "v1.2.3"})
	if err := root.Execute(); err != nil {
		t.Fatalf("update on current version: expected clean exit, got: %v", err)
	}
	if fetched {
		t.Error("update on current version: fetchBinary should not be called")
	}
	if !strings.Contains(out.String(), "already installed") {
		t.Errorf("expected the already-installed notice, got: %q", out.String())
	}

	// --force proceeds to the download.
	root = &cobra.Command{Use: "deeplo", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(UpdateCmd())
	root.SetArgs([]string{"update", "--version", "v1.2.3", "--force"})
	_ = root.Execute()
	if !fetched {
		t.Error("update --force: fetchBinary should be called")
	}
}

func TestUpdateNotice(t *testing.T) {
	cases := []struct {
		name, available, want string
		nativeErr             error
	}{
		{"native install", "9.9.9", "deeplo 9.9.9 is available. Run 'deeplo update' to install it.\n", nil},
		{"Docker install", "9.9.9", "deeplo 9.9.9 is available. Pull the new image to update.\n", errors.New("not native")},
		{"up to date", "", "", nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			overrideNative(t, testCase.nativeErr)
			overrideSystemctlExitZero(t, true)
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/health", serveJSON(api.HealthResponse{OK: true, Version: "0.1.0", UpdateAvailable: testCase.available}))
			mux.HandleFunc("/api/v1/status", serveJSON(api.StatusResponse{Targets: []api.TargetStatus{{Project: "web", Host: "vm-1", State: "in-sync"}}}))
			withAdminSocket(t, startFakeDaemon(t, mux))
			for _, run := range []struct {
				cmd  *cobra.Command
				args []string
			}{
				{VersionCmd(), []string{"version"}},
				{HealthCmd(), []string{"health"}},
				{DeploysCmd(), []string{"deploys", "state"}},
			} {
				out, errOut, err := runCmd(t, run.cmd, run.args)
				if err != nil || errOut != testCase.want || strings.Contains(out, "9.9.9") {
					t.Errorf("%v: stdout %q, stderr %q, err %v", run.args, out, errOut, err)
				}
			}
		})
	}
}

func TestUpdateNotice_DaemonStillRunsTheOldVersion(t *testing.T) {
	overrideNative(t, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", serveJSON(api.HealthResponse{OK: true, Version: "0.1.0", UpdateAvailable: build.Version}))
	withAdminSocket(t, startFakeDaemon(t, mux))
	_, errOut, err := runCmd(t, VersionCmd(), []string{"version"})
	want := "The daemon still runs deeplo 0.1.0. Run 'deeplo service restart' to switch to " + build.Version + ".\n"
	if err != nil || errOut != want {
		t.Errorf("stderr %q, want %q, err %v", errOut, want, err)
	}
}

func TestVersion_DoesNotWaitForAStuckDaemon(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	withAdminSocket(t, startFakeDaemon(t, mux))
	start := time.Now()
	out, errOut, err := runCmd(t, VersionCmd(), []string{"version"})
	if err != nil || out != "deeplo "+build.Version+"\n" || errOut != "" {
		t.Errorf("stdout %q, stderr %q, err %v", out, errOut, err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %s", elapsed)
	}
}

func TestVersion_WithoutADaemon(t *testing.T) {
	withAdminSocket(t, "/nonexistent.sock")
	out, errOut, err := runCmd(t, VersionCmd(), []string{"version"})
	if err != nil || out != "deeplo "+build.Version+"\n" || errOut != "" {
		t.Errorf("stdout %q, stderr %q, err %v", out, errOut, err)
	}
}
