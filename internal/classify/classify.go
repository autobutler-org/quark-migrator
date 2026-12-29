// Package classify distinguishes per-file failures from global errors per ADR 0001 section 7.
package classify

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/quark"
	"github.com/autobutler-org/quark-migrator/internal/upload"
)

// Kind describes how the migration runner should react to an error.
type Kind int

const (
	// KindNone indicates no error.
	KindNone Kind = iota
	// KindPerFile marks the single entry failed and continues with other entries.
	KindPerFile
	// KindGlobalTransient pauses/retries with backoff up to the outage window.
	KindGlobalTransient
	// KindGlobalStop halts all workers immediately while leaving remaining entries pending.
	KindGlobalStop
)

// CLI exit codes distinguishing clean completion, per-file failures, and global stops.
const (
	ExitOK              = 0
	ExitPerFileFailures = 1
	ExitGlobalError     = 2
)

// ErrDeviceNotFound indicates the target USB drive is no longer present on Quark.
var ErrDeviceNotFound = errors.New("target drive not found; plug the drive back in and re-run")

// DriveFullError indicates the target drive lacks free space for the remaining batch.
type DriveFullError struct {
	AvailableBytes int64
	NeededBytes    int64
}

func (e *DriveFullError) Error() string {
	return fmt.Sprintf("target drive full: need %d bytes, only %d bytes available", e.NeededBytes, e.AvailableBytes)
}

// HTTPStatusError wraps a non-2xx HTTP status returned by Quark.
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, strings.TrimSpace(e.Body))
}

// Result is the classification outcome for an error.
type Result struct {
	Kind    Kind
	Message string
}

// Classify categorizes err into per-file, global transient, or global stop.
func Classify(err error) Result {
	if err == nil {
		return Result{Kind: KindNone}
	}

	if errors.Is(err, quark.ErrUnauthorized) {
		return Result{Kind: KindGlobalStop, Message: "session token expired or revoked; run 'quark-migrator login' again"}
	}
	if errors.Is(err, ErrDeviceNotFound) {
		return Result{Kind: KindGlobalStop, Message: err.Error()}
	}
	var fullErr *DriveFullError
	if errors.As(err, &fullErr) {
		return Result{Kind: KindGlobalStop, Message: fullErr.Error()}
	}
	if errors.Is(err, context.Canceled) {
		return Result{Kind: KindGlobalStop, Message: "migration interrupted"}
	}
	if errors.Is(err, zip.ErrChecksum) {
		return Result{Kind: KindPerFile, Message: "zip CRC-32 checksum mismatch (corrupt archive entry)"}
	}
	if errors.Is(err, upload.ErrBadRequest) {
		return Result{Kind: KindPerFile, Message: err.Error()}
	}

	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusUnauthorized:
			return Result{Kind: KindGlobalStop, Message: "session token expired or revoked; run 'quark-migrator login' again"}
		case http.StatusNotFound:
			if strings.Contains(strings.ToLower(httpErr.Body), "device") || strings.Contains(strings.ToLower(httpErr.Body), "serial") {
				return Result{Kind: KindGlobalStop, Message: ErrDeviceNotFound.Error()}
			}
			return Result{Kind: KindPerFile, Message: httpErr.Error()}
		case http.StatusBadRequest:
			return Result{Kind: KindPerFile, Message: httpErr.Error()}
		case http.StatusInsufficientStorage:
			return Result{Kind: KindGlobalStop, Message: "target drive is out of space (HTTP 507)"}
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusInternalServerError:
			return Result{Kind: KindGlobalTransient, Message: httpErr.Error()}
		}
	}

	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
		return Result{Kind: KindGlobalTransient, Message: err.Error()}
	}

	// Default conservative classification: surface as per-file error unless clearly transport/global.
	return Result{Kind: KindPerFile, Message: err.Error()}
}

// Backoff tracks transient outage duration and computes exponential retry delays.
type Backoff struct {
	MaxWindow time.Duration
	Initial   time.Duration
	MaxDelay  time.Duration
	Now       func() time.Time

	startedAt time.Time
	attempt   int
}

// NewBackoff returns a Backoff with ADR 0001's default 10-minute outage window.
func NewBackoff() *Backoff {
	return &Backoff{
		MaxWindow: 10 * time.Minute,
		Initial:   1 * time.Second,
		MaxDelay:  30 * time.Second,
		Now:       time.Now,
	}
}

// Reset clears the outage timer after a successful request.
func (b *Backoff) Reset() {
	b.startedAt = time.Time{}
	b.attempt = 0
}

// Next returns the next retry delay, or (0, false) if MaxWindow has elapsed.
func (b *Backoff) Next() (time.Duration, bool) {
	nowFn := b.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	if b.startedAt.IsZero() {
		b.startedAt = now
	}
	if now.Sub(b.startedAt) >= b.MaxWindow {
		return 0, false
	}

	delay := b.Initial
	if delay <= 0 {
		delay = time.Second
	}
	for i := 0; i < b.attempt; i++ {
		delay *= 2
		if b.MaxDelay > 0 && delay >= b.MaxDelay {
			delay = b.MaxDelay
			break
		}
	}
	b.attempt++

	remaining := b.MaxWindow - now.Sub(b.startedAt)
	if delay > remaining {
		delay = remaining
	}
	return delay, true
}
