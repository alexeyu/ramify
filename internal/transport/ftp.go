package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"time"

	"github.com/jlaffaye/ftp"
)

const defaultFTPPort = 21

// FTPDialOptions configures a plain-FTP connection.
type FTPDialOptions struct {
	Host           string
	Port           int // 0 means defaultFTPPort
	Username       string
	Password       string
	ConnectTimeout time.Duration
	StallTimeout   time.Duration // 0 disables idle-stall protection
}

// FTPClient wraps a connected FTP (or FTPS, via explicit AUTH TLS)
// session. Not safe for concurrent use, matching the engine's model of
// one reused connection per endpoint worker.
type FTPClient struct {
	conn *ftp.ServerConn
}

// dialConfig is the union of what plain FTP and explicit-TLS FTPS need.
// ftp.go and ftps.go each expose a narrower, protocol-specific option
// type and funnel into the shared dial below.
type dialConfig struct {
	Host           string
	Port           int
	Username       string
	Password       string
	ConnectTimeout time.Duration
	StallTimeout   time.Duration
	explicitTLS    bool
	tlsConfig      *tls.Config
}

// DialFTP connects and authenticates over plain FTP.
func DialFTP(ctx context.Context, opts FTPDialOptions) (*FTPClient, error) {
	return dial(ctx, dialConfig{
		Host:           opts.Host,
		Port:           opts.Port,
		Username:       opts.Username,
		Password:       opts.Password,
		ConnectTimeout: opts.ConnectTimeout,
		StallTimeout:   opts.StallTimeout,
	})
}

func dial(ctx context.Context, cfg dialConfig) (*FTPClient, error) {
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(resolvePort(cfg.Port, defaultFTPPort)))

	var tlsConfig *tls.Config
	if cfg.explicitTLS {
		tlsConfig = resolveTLSConfig(cfg.Host, cfg.tlsConfig)
	}

	guard := &stallGuard{stallTimeout: cfg.StallTimeout}
	d := &ftpDialer{ctx: ctx, timeout: cfg.ConnectTimeout, guard: guard, tlsConfig: tlsConfig}

	conn, err := ftpDialAndLogin(addr, cfg, d)
	if err != nil {
		return nil, err
	}

	// Session is up: clear the connect deadline, switch to the idle stall
	// timeout, and detach d from the connect-scoped ctx, which later
	// data-connection dials must not inherit.
	if d.ctrlConn != nil {
		clearDeadline(d.ctrlConn)
	}
	d.ctx = context.Background()
	guard.markEstablished()
	return &FTPClient{conn: conn}, nil
}

// ftpDialer builds the custom net dial func jlaffaye/ftp uses for both the
// control and data connections. It keeps the control conn so dial can
// clear its connect-phase deadline once the session is established.
type ftpDialer struct {
	ctx       context.Context
	timeout   time.Duration
	guard     *stallGuard
	tlsConfig *tls.Config
	ctrlConn  net.Conn
}

// dial is the func handed to jlaffaye/ftp. It wraps every conn in a
// guardedConn, so that once the session is established an idle transfer
// trips the stall timeout instead of hanging.
func (d *ftpDialer) dial(network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: d.timeout}).DialContext(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	// The first dial is the control connection: hand back the guarded
	// conn (the library does its own AUTH TLS upgrade) with a deadline
	// covering banner/AUTH-TLS/login. Data dials must not inherit it.
	if d.ctrlConn == nil {
		armConnectDeadline(conn, d.timeout)
		d.ctrlConn = conn
		return d.guard.wrap(conn), nil
	}
	// Data connection: a custom dial func skips the library's own TLS
	// wrapping, so wrap it here with the same config (shared session
	// cache and ServerName) for servers that require a session resume.
	if d.tlsConfig != nil {
		return tls.Client(d.guard.wrap(conn), d.tlsConfig), nil
	}
	return d.guard.wrap(conn), nil
}

// ftpDialAndLogin opens the control connection through d's custom dial
// func and authenticates. Its deadline spans the whole connect+login
// sequence, catching a server that stalls mid-handshake.
func ftpDialAndLogin(addr string, cfg dialConfig, d *ftpDialer) (*ftp.ServerConn, error) {
	dialOpts := []ftp.DialOption{ftp.DialWithDialFunc(d.dial)}
	if cfg.explicitTLS {
		dialOpts = append(dialOpts, ftp.DialWithExplicitTLS(d.tlsConfig))
	}

	conn, err := ftp.Dial(addr, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	if err := conn.Login(cfg.Username, cfg.Password); err != nil {
		_ = conn.Quit()
		if isAuthRejected(err) {
			return nil, fmt.Errorf("login: %w: %w", ErrAuth, err)
		}
		return nil, fmt.Errorf("login: %w", err)
	}
	return conn, nil
}

// resolveTLSConfig fills in ServerName, ClientSessionCache, and MaxVersion
// where missing, working on a clone to leave the caller's config alone.
// Servers enforcing data-connection TLS resumption, pure-ftpd among them,
// need the first two set.
//
// The 1.2 cap on MaxVersion works around FTP's one-directional data
// connection (STOR only writes, RETR only reads): nothing ever drains a
// TLS 1.3 server's unprompted post-handshake NewSessionTicket messages,
// and closing the socket with that data still in the kernel buffer sends
// a TCP RST rather than a clean FIN. vsftpd and others then report
// "426 Failure reading network stream."
func resolveTLSConfig(host string, cfg *tls.Config) *tls.Config {
	resolved := &tls.Config{}
	if cfg != nil {
		resolved = cfg.Clone()
	}
	if resolved.ServerName == "" {
		resolved.ServerName = host
	}
	if resolved.ClientSessionCache == nil {
		resolved.ClientSessionCache = tls.NewLRUClientSessionCache(4)
	}
	if resolved.MaxVersion == 0 {
		resolved.MaxVersion = tls.VersionTLS12
	}
	return resolved
}

// Close ends the session with a QUIT.
func (c *FTPClient) Close() error {
	return c.conn.Quit()
}

// Delete removes remoteName, counting a missing file as success. The
// delete-first overwrite mode calls it before every upload, including the
// first one for a name that was never there.
func (c *FTPClient) Delete(remoteName string) error {
	err := c.conn.Delete(remoteName)
	if err == nil || isNotExist(err) {
		return nil
	}
	return err
}

// Upload streams r (size bytes total) to remoteName via STOR, reporting
// cumulative bytes through progress.
func (c *FTPClient) Upload(
	remoteName string, r io.Reader, size int64, progress func(sent, total int64),
) error {
	pr := &progressReader{r: r, total: size, onProgress: progress}
	return c.conn.Stor(remoteName, pr)
}

// Size returns the remote file's size in bytes via SIZE.
func (c *FTPClient) Size(remoteName string) (int64, error) {
	return c.conn.FileSize(remoteName)
}

// Verify checks localPath's size against the remote file's. jlaffaye/ftp
// exposes no FEAT/XCRC/XMD5/XSHA1 access, which limits FTP/FTPS
// verification to size.
func (c *FTPClient) Verify(localPath, remoteName string) (method string, err error) {
	return verifyBySize(localPath, remoteName, c.Size)
}

// isAuthRejected reports whether the server refused the credentials (530
// or 430). It excludes 421 "too many connections", which a retry can clear.
func isAuthRejected(err error) bool {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return tpErr.Code == ftp.StatusNotLoggedIn || tpErr.Code == ftp.StatusInvalidCredentials
	}
	return false
}

// isNotExist reports whether err is an FTP "file unavailable" response
// (RFC 959 code 550), which servers return for a DELE or RETR against a
// path that isn't there.
func isNotExist(err error) bool {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return tpErr.Code == ftp.StatusFileUnavailable
	}
	return false
}
