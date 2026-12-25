//go:build integration

// Root-package integration test, behind the "integration" build tag since
// it needs Docker. It skips, rather than fails, when Docker is out of
// reach. Run with:
//
//	go test -tags integration .
//
// internal/transport's integration tests dial transport.DialFTPS/DialSFTP
// directly. This one goes through LoadConfig/Upload, making it the only
// place dispatch.go's endpoint-worker logic (retry budgets, giving up
// early on a permanent error, InsecureSkipVerify wiring) meets a real
// server instead of dispatch_test.go's fakeUploader.
package ramify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexeyu/ramify/internal/testdocker"
	"github.com/alexeyu/ramify/internal/testservers"
	"github.com/alexeyu/ramify/internal/transport"
)

const (
	rootFTPSContainerName = "ramify-it-root-pureftpd"
	rootFTPSControlPort   = 12131
	rootFTPSDataPorts     = "30020-30029"
	rootFTPSUser          = "testuser"
	rootFTPSPassword      = "testpass"

	rootSFTPContainerName = "ramify-it-root-sftp"
	rootSFTPPort          = 12132
	rootSFTPUser          = "testuser"
	rootSFTPPassword      = "testpass"
)

var rootITHome string

func TestMain(m *testing.M) {
	if !testdocker.Available() {
		fmt.Println("skipping integration tests: docker not available")
		os.Exit(0)
	}

	var err error
	rootITHome, err = os.MkdirTemp("", "ramify-root-integration-home")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	// StartAtmozSFTP populates $HOME/.ssh/known_hosts; DialSFTP reads it.
	if err := os.Setenv("HOME", rootITHome); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	stopFTPS := startRootFTPS()
	stopSFTP := startRootSFTP()

	// os.Exit skips defers, so clean up here, before exiting.
	code := m.Run()
	stopSFTP()
	stopFTPS()
	_ = os.RemoveAll(rootITHome)

	os.Exit(code)
}

// startRootFTPS starts a pure-ftpd container presenting the same
// self-signed cert internal/transport's integration tests use, on its own
// port range so both suites can run at once.
func startRootFTPS() func() {
	certPath, err := filepath.Abs("internal/transport/testdata/pure-ftpd.pem")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	return testservers.StartPureFTPD(testservers.PureFTPDOptions{
		ContainerName: rootFTPSContainerName,
		ControlPort:   rootFTPSControlPort,
		DataPortRange: rootFTPSDataPorts,
		CertPath:      certPath,
		Username:      rootFTPSUser,
		Password:      rootFTPSPassword,
	})
}

// startRootSFTP starts an atmoz/sftp container on its own port, so both
// suites can run at once. Its chroot root stays unwritable, with only
// "upload" writable, giving
// TestIntegrationSFTPPermissionDeniedGivesUpEndToEnd a real
// SSH_FX_PERMISSION_DENIED. That root is the session's default cwd, where
// Upload's filepath.Base remote names land.
func startRootSFTP() func() {
	return testservers.StartAtmozSFTP(testservers.AtmozSFTPOptions{
		ContainerName:  rootSFTPContainerName,
		Port:           rootSFTPPort,
		Username:       rootSFTPUser,
		Password:       rootSFTPPassword,
		ChrootSubdir:   "upload",
		KnownHostsHome: rootITHome,
	})
}

func rootFTPSConfig(t *testing.T, insecureSkipVerify string) string {
	t.Helper()
	return writeConfig(t, fmt.Sprintf(`
endpoints:
  - name: root-ftps
    protocol: ftps
    host: 127.0.0.1
    port: %d
    username: %s
    password: %s
    insecure_skip_verify: %s
`, rootFTPSControlPort, rootFTPSUser, rootFTPSPassword, insecureSkipVerify))
}

func uploadOneFile(t *testing.T, endpoints []Endpoint) []UploadEvent {
	t.Helper()
	dir := t.TempDir()
	localPath := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(localPath, []byte("integration test payload\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return collectEvents(Upload(context.Background(), []string{localPath}, endpoints, Options{}))
}

// TestIntegrationInsecureSkipVerifyEndToEnd traces the
// insecure_skip_verify YAML flag past config.go's validation and into the
// TLS handshake: through LoadConfig/Upload, a self-signed cert fails
// verification by default and passes once the flag is set.
func TestIntegrationInsecureSkipVerifyEndToEnd(t *testing.T) {
	t.Run("true permits a self-signed cert", func(t *testing.T) {
		endpoints, err := LoadConfig(rootFTPSConfig(t, "true"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}

		// Ignore a stray FileErrorEvent from the endpoint's retry budget,
		// say the container's control port accepting TCP a moment before
		// pure-ftpd can TLS-handshake. What counts is the upload
		// succeeding, which a rejected self-signed cert would prevent.
		events := uploadOneFile(t, endpoints)
		if counts := countByType(events); counts["success"] != 1 {
			t.Errorf("expected the upload to eventually succeed, got %+v events", counts)
		}
	})

	t.Run("false rejects a self-signed cert", func(t *testing.T) {
		endpoints, err := LoadConfig(rootFTPSConfig(t, "false"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}

		events := uploadOneFile(t, endpoints)
		if counts := countByType(events); counts["success"] != 0 {
			t.Errorf("expected the self-signed cert to be rejected, got %+v events", counts)
		}
	})
}

func rootSFTPEndpoint() Endpoint {
	return Endpoint{
		Name:                          "root-sftp",
		Protocol:                      ProtocolSFTP,
		Host:                          "127.0.0.1",
		Port:                          rootSFTPPort,
		Username:                      rootSFTPUser,
		Password:                      rootSFTPPassword,
		Overwrite:                     OverwriteDeleteFirst,
		Attempts:                      3,
		RetryDelay:                    100 * time.Millisecond,
		ConnectTimeout:                10 * time.Second,
		StallTimeout:                  30 * time.Second,
		MaxConsecutiveConnectFailures: 3,
	}
}

// TestIntegrationRejectedLoginIsTriedOnce sends a wrong password to real
// FTPS and SFTP servers and expects one attempt, reported as ErrAuth.
func TestIntegrationRejectedLoginIsTriedOnce(t *testing.T) {
	ftps, err := LoadConfig(rootFTPSConfig(t, "true"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	for _, ep := range []Endpoint{ftps[0], rootSFTPEndpoint()} {
		t.Run(string(ep.Protocol), func(t *testing.T) {
			ep.Password = "wrong-password"
			events := uploadOneFile(t, []Endpoint{ep})
			if counts := countByType(events); counts["error"] != 1 || counts["success"] != 0 {
				t.Fatalf("expected exactly 1 failed login, got %+v", events)
			}
			for _, e := range events {
				if fe, ok := e.(FileErrorEvent); ok && !errors.Is(fe.Err, transport.ErrAuth) {
					t.Errorf("expected ErrAuth, got %v", fe.Err)
				}
			}
		})
	}
}

// TestIntegrationSFTPPermissionDeniedGivesUpEndToEnd drives dispatch.go's
// isPermanentErr/EndpointGivenUpEvent path with a real permission-denied
// response, where dispatch_test.go uses errors.New stand-ins.
// isPermanentErr leans on pkg/sftp normalizing SSH_FX_PERMISSION_DENIED
// into os.ErrPermission, and only a real SFTP server confirms that.
//
// The login user can't write atmoz/sftp's chroot root, where Upload's
// filepath.Base remote names land for want of a per-endpoint remote
// directory. Every upload here fails alike, so the endpoint gives up
// after the first file's first attempt, leaving the rest of its Attempts
// budget and the second file alone.
func TestIntegrationSFTPPermissionDeniedGivesUpEndToEnd(t *testing.T) {
	dir := t.TempDir()
	var files []string
	for _, name := range []string{"a.txt", "b.txt"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("payload\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, path)
	}

	events := collectEvents(Upload(
		context.Background(), files, []Endpoint{rootSFTPEndpoint()}, Options{},
	))

	counts := countByType(events)
	if counts["success"] != 0 {
		t.Errorf("expected no successful uploads, got %+v events", counts)
	}
	if counts["error"] != 1 {
		t.Errorf(
			"expected exactly 1 error (no retries burned on a permanent error), got %+v events",
			counts)
	}
	if counts["given_up"] != 1 {
		t.Fatalf("expected exactly 1 EndpointGivenUpEvent, got %+v events", counts)
	}

	var givenUp EndpointGivenUpEvent
	for _, e := range events {
		if g, ok := e.(EndpointGivenUpEvent); ok {
			givenUp = g
		}
	}
	if len(givenUp.SkippedFiles) != 1 || givenUp.SkippedFiles[0] != files[1] {
		t.Errorf("expected the second file to be reported skipped, got %+v", givenUp.SkippedFiles)
	}
}

// TestIntegrationDryRunWriteProbeEndToEnd runs the --dry-run write probe
// against real servers. It passes on the writable FTPS target and, on the
// SFTP endpoint with the unwritable chroot root, catches upfront the
// permission problem TestIntegrationSFTPPermissionDeniedGivesUpEndToEnd
// hits mid-transfer.
func TestIntegrationDryRunWriteProbeEndToEnd(t *testing.T) {
	t.Run("passes on a writable endpoint", func(t *testing.T) {
		endpoints, err := LoadConfig(rootFTPSConfig(t, "true"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}

		events := collectEvents(Upload(
			context.Background(), []string{"a.jpg", "b.jpg"}, endpoints, Options{DryRun: true},
		))

		dr := singleDryRunEvent(t, events)
		if dr.Err != nil {
			t.Errorf("expected the write probe to pass on a writable endpoint, got %v", dr.Err)
		}
		if dr.Files != 2 {
			t.Errorf("expected Files=2, got %d", dr.Files)
		}
	})

	t.Run("fails on an unwritable target", func(t *testing.T) {
		events := collectEvents(Upload(
			context.Background(), []string{"a.jpg"}, []Endpoint{rootSFTPEndpoint()}, Options{DryRun: true},
		))

		dr := singleDryRunEvent(t, events)
		if dr.Err == nil {
			t.Error("expected the write probe to fail on an unwritable target")
		}
	})
}

func singleDryRunEvent(t *testing.T, events []UploadEvent) DryRunEvent {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 event for a dry run, got %d: %+v", len(events), events)
	}
	dr, ok := events[0].(DryRunEvent)
	if !ok {
		t.Fatalf("expected a DryRunEvent, got %T", events[0])
	}
	return dr
}
