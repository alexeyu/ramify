package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const defaultSFTPPort = 22

// SFTPDialOptions configures an SSH/SFTP connection. With both Password
// and PrivateKeyPath set, the key wins and Password serves as its
// passphrase; otherwise whichever one is set stands alone.
type SFTPDialOptions struct {
	Host           string
	Port           int // 0 means defaultSFTPPort
	Username       string
	Password       string
	PrivateKeyPath string
	ConnectTimeout time.Duration
	StallTimeout   time.Duration // 0 disables idle-stall protection
}

// SFTPClient wraps a connected SSH+SFTP session. Not safe for concurrent
// use.
type SFTPClient struct {
	sshConn *ssh.Client
	sftp    *sftp.Client
}

// DialSFTP connects over SSH and opens an SFTP session. It checks the
// remote host key against ~/.ssh/known_hosts and fails on an unrecognized
// host, leaving the user to add it with `ssh` as OpenSSH would.
func DialSFTP(ctx context.Context, opts SFTPDialOptions) (*SFTPClient, error) {
	cfg, err := sshClientConfig(opts)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(opts.Host, strconv.Itoa(resolvePort(opts.Port, defaultSFTPPort)))
	conn, err := (&net.Dialer{Timeout: opts.ConnectTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	armConnectDeadline(conn, opts.ConnectTimeout)

	// Wrap the conn so that, once established, an idle SFTP transfer trips
	// the stall timeout. The guard stays passive until then, keeping the
	// connect deadline in force through handshake and subsystem open.
	guard := &stallGuard{stallTimeout: opts.StallTimeout}
	client, err := openSFTP(guard.wrap(conn), addr, cfg)
	if err != nil {
		return nil, err
	}

	// Session is up: clear the connect deadline and hand transfers over to
	// the idle stall timeout.
	clearDeadline(conn)
	guard.markEstablished()
	return client, nil
}

// sshClientConfig assembles the SSH client config: auth methods from the
// endpoint's password or key, plus host-key verification against the
// user's known_hosts.
func sshClientConfig(opts SFTPDialOptions) (*ssh.ClientConfig, error) {
	auth, err := sftpAuthMethods(opts)
	if err != nil {
		return nil, err
	}
	hostKeyCallback, err := knownHostsCallback()
	if err != nil {
		return nil, fmt.Errorf("known_hosts: %w", err)
	}
	return &ssh.ClientConfig{
		User:            opts.Username,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         opts.ConnectTimeout,
	}, nil
}

// openSFTP runs the SSH handshake over conn and opens an SFTP subsystem
// on top, returning a ready client. It closes conn on any failure.
func openSFTP(conn net.Conn, addr string, cfg *ssh.ClientConfig) (*SFTPClient, error) {
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		if isSSHAuthRejected(err) {
			return nil, fmt.Errorf("ssh handshake: %w: %w", ErrAuth, err)
		}
		return nil, fmt.Errorf("ssh handshake: %w", err)
	}

	client := ssh.NewClient(sshConn, chans, reqs)
	// UseConcurrentWrites: pkg/sftp defaults to one write packet in flight
	// at a time, capping throughput at maxPacket/RTT. Concurrent writes
	// pipeline several packets, which an upload tool needs.
	sftpClient, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true))
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("open sftp session: %w", err)
	}
	return &SFTPClient{sshConn: client, sftp: sftpClient}, nil
}

// isSSHAuthRejected matches error text: x/crypto/ssh has no typed error for
// this. TestIntegrationRejectedLoginIsTriedOnce fails if the text changes.
func isSSHAuthRejected(err error) bool {
	return err != nil && strings.Contains(err.Error(), "ssh: unable to authenticate")
}

func sftpAuthMethods(opts SFTPDialOptions) ([]ssh.AuthMethod, error) {
	if opts.PrivateKeyPath != "" {
		signer, err := loadPrivateKey(opts.PrivateKeyPath, opts.Password)
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	}
	if opts.Password != "" {
		return []ssh.AuthMethod{ssh.Password(opts.Password)}, nil
	}
	return nil, errors.New("sftp requires a password or private key")
}

// loadPrivateKey parses path as an unencrypted key first, since a set
// Password says nothing about whether the key is protected, and falls
// back to passphrase parsing when the key demands it.
func loadPrivateKey(path, passphrase string) (ssh.Signer, error) {
	keyBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err == nil {
		return signer, nil
	}
	var passErr *ssh.PassphraseMissingError
	if !errors.As(err, &passErr) {
		return nil, err
	}
	if passphrase == "" {
		return nil, fmt.Errorf(
			"key is passphrase-protected but no password was provided to use as its passphrase: %w", err)
	}
	return ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(passphrase))
}

func knownHostsCallback() (ssh.HostKeyCallback, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(home, ".ssh", "known_hosts")
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf(
			"%s not found or unreadable - connect once with `ssh` to add the host, then retry: %w",
			path, err)
	}
	return knownhosts.New(path)
}

// Close ends the SFTP session and the underlying SSH connection.
func (c *SFTPClient) Close() error {
	return errors.Join(c.sftp.Close(), c.sshConn.Close())
}

// Delete removes remoteName, counting a missing file as success. The
// delete-first overwrite mode calls it before every upload, including the
// first one for a name that was never there.
func (c *SFTPClient) Delete(remoteName string) error {
	err := c.sftp.Remove(remoteName)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Upload streams r (size bytes total) to remoteName, reporting cumulative
// bytes through progress.
func (c *SFTPClient) Upload(
	remoteName string, r io.Reader, size int64, progress func(sent, total int64),
) error {
	f, err := c.sftp.Create(remoteName)
	if err != nil {
		return err
	}
	return streamToClose(f, r, size, progress)
}

// streamToClose copies r into w and then closes w, returning the close
// error when the copy itself succeeded. Some servers report quota,
// gateway scanning, or delayed-write failures at close alone.
func streamToClose(
	w io.WriteCloser, r io.Reader, size int64, progress func(sent, total int64),
) error {
	pr := &progressReader{r: r, total: size, onProgress: progress}
	_, copyErr := io.Copy(w, pr)
	closeErr := w.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// Size returns the remote file's size in bytes.
func (c *SFTPClient) Size(remoteName string) (int64, error) {
	info, err := c.sftp.Stat(remoteName)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Verify checks localPath's size against the remote file's. SFTP has no
// standard remote-hash command, which limits it to size, as with
// FTP/FTPS.
func (c *SFTPClient) Verify(localPath, remoteName string) (method string, err error) {
	return verifyBySize(localPath, remoteName, c.Size)
}
