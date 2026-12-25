package ramify

import (
	"context"
	"strconv"
	"time"
)

// LoadConfig applies these to any endpoint, or to the config file as a
// whole, that leaves the value unset.
const (
	DefaultAttempts       = 3
	DefaultRetryDelay     = 2 * time.Second
	DefaultConnectTimeout = 30 * time.Second
	DefaultStallTimeout   = 5 * time.Minute
	// DefaultMaxConsecutiveConnectFailures is a floor independent of
	// Attempts, so even Attempts: 1 gets a few tries across the batch
	// before the worker writes the endpoint off over one connect blip.
	DefaultMaxConsecutiveConnectFailures = 3
)

// Protocol identifies which transport an Endpoint uses.
type Protocol string

const (
	ProtocolFTP  Protocol = "ftp"
	ProtocolFTPS Protocol = "ftps"
	ProtocolSFTP Protocol = "sftp"
)

// OverwriteMode controls how an existing remote file with the same name is
// handled before upload.
type OverwriteMode string

const (
	// OverwriteDeleteFirst deletes any existing remote file before
	// uploading. It's the default, since some servers reject a PUT over
	// an existing file.
	OverwriteDeleteFirst OverwriteMode = "delete-first"
	// OverwriteDirect uploads straight over any existing remote file,
	// closing the window where delete-first leaves the name missing on
	// the server.
	OverwriteDirect OverwriteMode = "direct"
)

// Endpoint is one remote destination. LoadConfig returns these with the
// config's global defaults already merged in.
type Endpoint struct {
	Name     string
	Protocol Protocol
	Host     string
	Port     int
	Username string
	Password string
	// PrivateKey is a path to an SSH private key file, used by the sftp
	// protocol as an alternative to Password.
	PrivateKey string
	Overwrite  OverwriteMode
	// InsecureSkipVerify disables TLS certificate verification for the
	// ftps protocol. It accepts any certificate, so keep it to
	// self-signed test servers.
	InsecureSkipVerify bool

	Attempts       int
	RetryDelay     time.Duration
	ConnectTimeout time.Duration
	// StallTimeout bounds how long a transfer may go without forward
	// progress; zero disables idle-stall protection.
	StallTimeout time.Duration
	// MaxConsecutiveConnectFailures bounds how many connect failures in a
	// row this endpoint tolerates across the batch, independent of
	// Attempts. Past that, the worker skips every remaining file.
	MaxConsecutiveConnectFailures int
}

// Options holds the run-wide switches for Upload, separate from
// per-endpoint config.
type Options struct {
	// NoVerify turns off the post-upload size/hash verification, which is
	// on by default.
	NoVerify bool
	// DryRun authenticates to each endpoint, round-trips a throwaway probe
	// file to prove the target directory takes writes, and reports how
	// many files a real run would upload. It never opens those files.
	DryRun bool
}

// UploadEvent is what Upload sends on its channel. Consumers type-switch
// to tell the kinds below apart.
type UploadEvent interface {
	uploadEvent()
}

// Duration wraps time.Duration so an event's timing field marshals to
// JSON as seconds with two decimals, matching the text output, rather
// than as a raw nanosecond count.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return strconv.AppendFloat(nil, time.Duration(d).Seconds(), 'f', 2, 64), nil
}

// FileStartEvent reports that an endpoint worker is about to attempt one
// file. It arrives once per attempt, before delete/upload/verify and
// before any ProgressEvent, so a long transfer announces itself early.
type FileStartEvent struct {
	Endpoint string `json:"endpoint"`
	File     string `json:"file"`
	Attempt  int    `json:"attempt"`
}

func (FileStartEvent) uploadEvent() {}

// ProgressEvent reports byte-level upload progress for one file on one
// endpoint. Upload always sends these; a consumer that wants no progress
// detail ignores them, as the CLI does outside --verbose.
type ProgressEvent struct {
	Endpoint   string `json:"endpoint"`
	File       string `json:"file"`
	BytesSent  int64  `json:"bytesSent"`
	TotalBytes int64  `json:"totalBytes"`
}

func (ProgressEvent) uploadEvent() {}

// FileSuccessEvent reports one file uploaded on one endpoint, and
// verified unless NoVerify.
type FileSuccessEvent struct {
	Endpoint string `json:"endpoint"`
	File     string `json:"file"`
	// VerifyMethod names the check the transport ran ("size",
	// "size+hash"), or "" under NoVerify.
	VerifyMethod string `json:"verifyMethod,omitempty"`
	// Elapsed covers the successful attempt's delete, upload, and
	// verification, excluding earlier failed attempts and their backoff.
	Elapsed Duration `json:"durationSec"`
}

func (FileSuccessEvent) uploadEvent() {}

// FileErrorEvent reports a single failed attempt (upload or verification)
// for a file on one endpoint. Attempt is 1-based; the worker keeps
// retrying up to the endpoint's Attempts budget.
type FileErrorEvent struct {
	Endpoint string `json:"endpoint"`
	File     string `json:"file"`
	Attempt  int    `json:"attempt"`
	Reason   string `json:"reason"`
	// Err is the underlying error. JSON output skips it, since an error
	// has no exported fields and Reason already carries its message.
	Err error `json:"-"`
}

func (FileErrorEvent) uploadEvent() {}

// EndpointUnreachableEvent reports that one endpoint's worker hit
// ConsecutiveFailures connect failures in a row and abandoned the rest of
// the batch. One event covers every skipped file.
type EndpointUnreachableEvent struct {
	Endpoint            string   `json:"endpoint"`
	ConsecutiveFailures int      `json:"consecutiveFailures"`
	SkippedFiles        []string `json:"skippedFiles"`
}

func (EndpointUnreachableEvent) uploadEvent() {}

// EndpointGivenUpEvent reports that one endpoint's worker abandoned the
// rest of the batch after an unrecoverable error, such as rejected
// credentials or an SFTP permission-denied response. One event covers
// every skipped file.
type EndpointGivenUpEvent struct {
	Endpoint     string   `json:"endpoint"`
	Reason       string   `json:"reason"`
	SkippedFiles []string `json:"skippedFiles"`
}

func (EndpointGivenUpEvent) uploadEvent() {}

// EndpointDoneEvent reports that one endpoint's worker has finished every
// file, by upload or by giving up, and disconnected.
type EndpointDoneEvent struct {
	Endpoint  string `json:"endpoint"`
	Succeeded int    `json:"succeeded"`
	Failed    int    `json:"failed"`
	// Elapsed is the worker's total time across the batch, including
	// connects, retries, and backoff.
	Elapsed Duration `json:"durationSec"`
}

func (EndpointDoneEvent) uploadEvent() {}

// DryRunEvent reports the outcome of one endpoint's --dry-run preflight.
// Under Options.DryRun each endpoint sends exactly one of these in place
// of its per-file events.
type DryRunEvent struct {
	Endpoint string `json:"endpoint"`
	// Files is how many files a real run would upload to this endpoint,
	// meaningful only when Err is nil.
	Files int `json:"files"`
	// Err holds whatever failed: the connect, the login, or the write
	// probe. A nil Err means the endpoint is reachable and writable.
	Err error `json:"-"`
}

func (DryRunEvent) uploadEvent() {}

// Upload sends files to every endpoint, one goroutine each, retrying per
// Endpoint.Attempts/RetryDelay. The channel closes once every worker
// finishes; canceling ctx leaves in-flight transfers running.
//
// Keep receiving until the channel closes. Workers send unbuffered, so a
// caller that stops ranging early (returning on the first error, say)
// blocks every worker forever on its next send.
func Upload(
	ctx context.Context, files []string, endpoints []Endpoint, opts Options,
) <-chan UploadEvent {
	events := make(chan UploadEvent)
	go func() {
		defer close(events)
		dispatch(ctx, files, endpoints, opts, events)
	}()
	return events
}
