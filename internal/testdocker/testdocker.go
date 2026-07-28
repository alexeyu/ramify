// Package testdocker provides the Docker container lifecycle helpers this
// repo's integration tests share (those tests sit behind the "integration"
// build tag in their own packages). It carries no build tag of its own,
// having no test-only imports, and nothing else references it.
package testdocker

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"time"
)

// Available reports whether a Docker daemon is reachable.
func Available() bool {
	return exec.Command("docker", "info").Run() == nil
}

// Run starts a container via `docker run -d --name name runArgs...`,
// force-removing any leftover of the same name from a previous run first.
// It exits the process on failure, which suits its caller: TestMain, where
// m.Run()'s os.Exit would skip a deferred cleanup anyway.
func Run(name string, runArgs ...string) {
	Remove(name)

	args := append([]string{"run", "-d", "--name", name}, runArgs...)
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		fmt.Printf("docker %v failed: %v\n%s\n", args, err, out)
		os.Exit(1)
	}
}

// Remove force-removes a container by name, ignoring errors, so cleanup
// can call it whether or not the container exists.
func Remove(name string) {
	_ = exec.Command("docker", "rm", "-f", name).Run()
}

// WaitForPort blocks until addr accepts TCP connections, or exits the
// process once timeout elapses.
func WaitForPort(addr string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	fmt.Printf("timed out waiting for %s to accept connections\n", addr)
	os.Exit(1)
}
