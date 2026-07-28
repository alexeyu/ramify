package transport

import (
	"context"
	"crypto/tls"
	"time"
)

// FTPSDialOptions configures an explicit-AUTH-TLS FTP connection (the
// ftps protocol). The control connection starts on port 21 like plain FTP
// and upgrades via AUTH TLS, leaving implicit FTPS unsupported.
type FTPSDialOptions struct {
	Host           string
	Port           int // 0 means defaultFTPPort
	Username       string
	Password       string
	ConnectTimeout time.Duration
	StallTimeout   time.Duration // 0 disables idle-stall protection
	// TLSConfig overrides the default. Optional: resolveTLSConfig fills in
	// ServerName and ClientSessionCache when left unset, which many
	// servers require for their data connections.
	TLSConfig *tls.Config
}

// DialFTPS connects and authenticates over FTP with explicit AUTH TLS.
// It returns the same FTPClient as DialFTP, since once connected the two
// behave alike for upload/delete/verify/list.
func DialFTPS(ctx context.Context, opts FTPSDialOptions) (*FTPClient, error) {
	return dial(ctx, dialConfig{
		Host:           opts.Host,
		Port:           opts.Port,
		Username:       opts.Username,
		Password:       opts.Password,
		ConnectTimeout: opts.ConnectTimeout,
		StallTimeout:   opts.StallTimeout,
		explicitTLS:    true,
		tlsConfig:      opts.TLSConfig,
	})
}
