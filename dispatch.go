package ramify

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/alexeyu/ramify/internal/transport"
)

// uploader is the per-protocol transport an endpoint worker drives. The
// worker connects once per Endpoint and reuses it across the batch, until
// a failure disconnects it and the next attempt reconnects fresh.
type uploader interface {
	Connect(ctx context.Context, ep Endpoint) error
	Disconnect(ctx context.Context) error
	// Delete must treat a missing remote file as success. Under
	// OverwriteDeleteFirst the worker calls it before every upload.
	Delete(ctx context.Context, remoteName string) error
	Upload(ctx context.Context, localPath, remoteName string, progress func(sent, total int64)) error
	// Verify compares the just-uploaded local file against its remote
	// copy. method names the check that ran (e.g. "size", "size+hash") so
	// callers can surface the weaker guarantee.
	Verify(ctx context.Context, localPath, remoteName string) (method string, err error)
}

func dispatch(
	ctx context.Context, files []string, endpoints []Endpoint, opts Options, events chan<- UploadEvent,
) {
	var wg sync.WaitGroup
	for _, ep := range endpoints {
		wg.Go(func() {
			runEndpoint(ctx, ep, files, opts, events)
		})
	}
	wg.Wait()
}

func runEndpoint(
	ctx context.Context, ep Endpoint, files []string, opts Options, events chan<- UploadEvent,
) {
	up, err := newUploader(ep.Protocol)
	if err != nil {
		if opts.DryRun {
			events <- DryRunEvent{Endpoint: ep.Name, Err: err}
		} else {
			failAllFiles(ep, files, err, events)
		}
		return
	}

	if opts.DryRun {
		runDryRun(ctx, up, ep, files, events)
		return
	}

	(&endpointWorker{ctx: ctx, ep: ep, opts: opts, events: events, up: up}).run(files)
}

// endpointWorker uploads a batch of files to one endpoint over a single
// reused connection, reconnecting and retrying per Attempts/RetryDelay.
// It owns the connection's lifecycle, freeing the retry loop of it.
type endpointWorker struct {
	ctx    context.Context
	ep     Endpoint
	opts   Options
	events chan<- UploadEvent
	up     uploader

	connected bool
	// consecutiveConnectFailures counts connect failures since the last
	// success. It persists across files, so a dead server never earns a
	// fresh Attempts budget with each new file.
	consecutiveConnectFailures int
	// permanentErr holds a rejected login or an isPermanentErr transfer
	// error. Once it's set, the worker skips the rest of the batch, which
	// would hit the same error.
	permanentErr error
}

// run uploads every file in order, tallies the outcome, and emits the
// terminating EndpointDoneEvent.
func (w *endpointWorker) run(files []string) {
	defer w.disconnect()

	start := time.Now()
	succeeded, failed := 0, 0
	for i, file := range files {
		if w.ctx.Err() != nil {
			failed += len(files) - i
			break
		}
		if w.circuitOpen() {
			failed += w.skipRemaining(files[i:])
			break
		}
		if w.uploadFile(file) {
			succeeded++
		} else {
			failed++
		}
		if w.permanentErr != nil {
			if rest := files[i+1:]; len(rest) > 0 {
				failed += w.skipGivenUp(rest)
			}
			break
		}
	}

	w.events <- EndpointDoneEvent{
		Endpoint: w.ep.Name, Succeeded: succeeded, Failed: failed, Elapsed: Duration(time.Since(start)),
	}
}

// circuitOpen reports whether consecutiveConnectFailures has reached
// MaxConsecutiveConnectFailures, making the endpoint unreachable for the
// rest of the batch.
func (w *endpointWorker) circuitOpen() bool {
	return w.consecutiveConnectFailures >= w.ep.MaxConsecutiveConnectFailures
}

// skipRemaining marks every file in files as failed without connecting,
// reporting them in one EndpointUnreachableEvent. Returns len(files) for
// the caller's tally.
func (w *endpointWorker) skipRemaining(files []string) int {
	w.events <- EndpointUnreachableEvent{
		Endpoint:            w.ep.Name,
		ConsecutiveFailures: w.consecutiveConnectFailures,
		SkippedFiles:        files,
	}
	return len(files)
}

// skipGivenUp marks every file in files as failed without attempting
// them, once permanentErr has ruled out further work on this endpoint.
// Returns len(files) for the caller's tally.
func (w *endpointWorker) skipGivenUp(files []string) int {
	w.events <- EndpointGivenUpEvent{
		Endpoint:     w.ep.Name,
		Reason:       w.permanentErr.Error(),
		SkippedFiles: files,
	}
	return len(files)
}

// uploadFile uploads one file, retrying up to the endpoint's Attempts
// budget, and reports whether it succeeded.
func (w *endpointWorker) uploadFile(file string) bool {
	remoteName := filepath.Base(file)
	for attempt := 1; attempt <= w.ep.Attempts; attempt++ {
		if w.ctx.Err() != nil {
			return false
		}

		if !w.connected {
			switch w.connect(file, attempt) {
			case connectCanceled, connectRejected:
				return false
			case connectFailed:
				if w.circuitOpen() {
					w.reportGivingUp(file, attempt)
					return false
				}
				w.sleepBeforeRetry(attempt)
				continue
			}
		}

		w.events <- FileStartEvent{Endpoint: w.ep.Name, File: file, Attempt: attempt}
		start := time.Now()
		method, err := w.transfer(file, remoteName)
		if err != nil {
			w.events <- FileErrorEvent{
				Endpoint: w.ep.Name, File: file, Attempt: attempt, Reason: err.Error(), Err: err,
			}
			w.disconnect()
			if isPermanentErr(err) {
				w.permanentErr = err
				return false
			}
			w.sleepBeforeRetry(attempt)
			continue
		}

		w.events <- FileSuccessEvent{
			Endpoint: w.ep.Name, File: file, VerifyMethod: method, Elapsed: Duration(time.Since(start)),
		}
		return true
	}
	return false
}

// isPermanentErr reports whether repeating the identical
// delete/upload/verify call is hopeless, so the worker can stop spending
// the Attempts budget and the rest of the batch on this endpoint.
//
// In practice this matches SFTP alone: pkg/sftp normalizes an
// SSH_FX_PERMISSION_DENIED response into os.ErrPermission, while
// jlaffaye/ftp surfaces raw textproto reply codes that never match here,
// leaving FTP/FTPS retry behavior untouched.
func isPermanentErr(err error) bool {
	return errors.Is(err, os.ErrPermission)
}

type connectResult int

const (
	connectOK connectResult = iota
	connectFailed
	connectRejected
	connectCanceled
)

// connect opens the reused connection, bounding the whole connect+login
// sequence with ConnectTimeout. A failure that comes down to ctx
// cancellation reports connectCanceled and sends no event. Rejected
// credentials set permanentErr and report connectRejected.
func (w *endpointWorker) connect(file string, attempt int) connectResult {
	connectCtx, cancel := context.WithTimeout(w.ctx, w.ep.ConnectTimeout)
	err := w.up.Connect(connectCtx, w.ep)
	cancel()
	if err != nil {
		if w.ctx.Err() != nil {
			return connectCanceled
		}
		w.consecutiveConnectFailures++
		w.events <- FileErrorEvent{
			Endpoint: w.ep.Name, File: file, Attempt: attempt,
			Reason: "connect: " + err.Error(), Err: err,
		}
		if errors.Is(err, transport.ErrAuth) {
			w.permanentErr = err
			return connectRejected
		}
		return connectFailed
	}
	w.consecutiveConnectFailures = 0
	w.connected = true
	return connectOK
}

// reportGivingUp explains why a file's attempt loop stopped short of its
// Attempts budget: the circuit breaker tripped mid-file, which happens
// when MaxConsecutiveConnectFailures < Attempts.
func (w *endpointWorker) reportGivingUp(file string, attempt int) {
	err := fmt.Errorf(
		"endpoint unreachable: %d consecutive connect failures, giving up on this file",
		w.consecutiveConnectFailures,
	)
	w.events <- FileErrorEvent{
		Endpoint: w.ep.Name, File: file, Attempt: attempt, Reason: err.Error(), Err: err,
	}
}

// transfer runs the delete/upload/verify sequence for one file on the
// live connection. It returns the verification method used ("" when
// NoVerify skipped it) or the first error it hits.
func (w *endpointWorker) transfer(localPath, remoteName string) (verifyMethod string, err error) {
	if w.ep.Overwrite == OverwriteDeleteFirst {
		if err := w.up.Delete(w.ctx, remoteName); err != nil {
			return "", fmt.Errorf("delete existing remote file: %w", err)
		}
	}

	if err := w.up.Upload(w.ctx, localPath, remoteName, func(sent, total int64) {
		w.events <- ProgressEvent{
			Endpoint: w.ep.Name, File: localPath, BytesSent: sent, TotalBytes: total,
		}
	}); err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}

	if w.opts.NoVerify {
		return "", nil
	}
	method, err := w.up.Verify(w.ctx, localPath, remoteName)
	if err != nil {
		return "", fmt.Errorf("verify: %w", err)
	}
	return method, nil
}

// disconnect closes the connection if one is open, resetting state so the
// next attempt reconnects from scratch. Safe to call either way.
func (w *endpointWorker) disconnect() {
	if w.connected {
		_ = w.up.Disconnect(w.ctx)
		w.connected = false
	}
}

// sleepBeforeRetry waits RetryDelay before the next attempt. After the
// final attempt it returns at once, with nothing left to wait for.
func (w *endpointWorker) sleepBeforeRetry(attempt int) {
	if attempt < w.ep.Attempts {
		sleepRetryDelay(w.ctx, w.ep.RetryDelay)
	}
}

// runDryRun preflights one endpoint: authenticate, round-trip a throwaway
// probe file to prove the target directory takes writes, then report how
// many files a real run would upload. It never opens those files.
func runDryRun(
	ctx context.Context,
	up uploader,
	ep Endpoint,
	files []string,
	events chan<- UploadEvent,
) {
	connectCtx, cancel := context.WithTimeout(ctx, ep.ConnectTimeout)
	err := up.Connect(connectCtx, ep)
	cancel()
	if err != nil {
		events <- DryRunEvent{Endpoint: ep.Name, Err: err}
		return
	}
	defer func() { _ = up.Disconnect(ctx) }()

	if err := probeWritable(ctx, up); err != nil {
		events <- DryRunEvent{Endpoint: ep.Name, Err: err}
		return
	}
	events <- DryRunEvent{Endpoint: ep.Name, Files: len(files)}
}

// probeWritable proves the endpoint's target directory accepts writes by
// uploading a tiny file under a unique name and deleting it. This is the
// one remote change a dry run makes, and it undoes it.
func probeWritable(ctx context.Context, up uploader) error {
	local, err := newProbeFile()
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(local) }()

	remote := probeRemoteName()
	if err := up.Upload(ctx, local, remote, func(sent, total int64) {}); err != nil {
		return fmt.Errorf("write probe: %w", err)
	}
	if err := up.Delete(ctx, remote); err != nil {
		return fmt.Errorf("write probe cleanup: left %q on server: %w", remote, err)
	}
	return nil
}

// newProbeFile writes a throwaway local file for the write probe and
// returns its path; the caller removes it.
func newProbeFile() (string, error) {
	f, err := os.CreateTemp("", "ramify-probe-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("ramify dry-run write probe\n"); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// probeRemoteName returns a collision-resistant name, keeping the probe
// clear of real uploads and of other endpoints' probes. The name skips a
// leading dot on purpose: servers like pure-ftpd reject dotfile writes.
func probeRemoteName() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("ramify-probe-%x.tmp", b)
}

func failAllFiles(ep Endpoint, files []string, err error, events chan<- UploadEvent) {
	for _, f := range files {
		events <- FileErrorEvent{Endpoint: ep.Name, File: f, Attempt: 1, Reason: err.Error(), Err: err}
	}
	events <- EndpointDoneEvent{Endpoint: ep.Name, Succeeded: 0, Failed: len(files)}
}

func sleepRetryDelay(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
