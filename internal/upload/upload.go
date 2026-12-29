// Package upload streams zip entries directly into Quark multipart uploads
// without buffering to memory or local disk, aborting mid-part on CRC failure.
package upload

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/quark"
)

const (
	defaultCopyBufSize = 64 * 1024
	baseTimeout        = 60 * time.Second
	defaultMinRateBPS  = 100 * 1024 // 100 KiB/s conservative floor for timeout scaling
)

// ErrConflict is returned when Quark answers HTTP 409 because a file already exists at the destination.
var ErrConflict = errors.New("destination file already exists (HTTP 409)")

// ErrBadRequest is returned when Quark refuses a file name or request with HTTP 400.
var ErrBadRequest = errors.New("quark refused upload request (HTTP 400)")

// Options configures a single streaming multipart upload.
type Options struct {
	RootDir        string
	FileName       string
	Serial         string
	KeepBoth       bool
	APIPrefix      string // defaults to "/api/v0"
	MinBytesPerSec int64  // optional rate floor used to scale request timeout
}

// Result holds the server-confirmed destination path of a landed upload.
type Result struct {
	LandedPath string
	BytesSent  int64
}

// ScaledTimeout computes a request timeout scaled to sizeBytes so large files on slow Wi-Fi
// never trip a fixed short timeout.
func ScaledTimeout(sizeBytes uint64, minBytesPerSec int64) time.Duration {
	if minBytesPerSec <= 0 {
		minBytesPerSec = defaultMinRateBPS
	}
	extraSec := sizeBytes / uint64(minBytesPerSec)
	return baseTimeout + time.Duration(extraSec)*time.Second
}

// ZipEntry streams zf directly into a one-file multipart POST to Quark.
// If zf returns a CRC-32 mismatch (zip.ErrChecksum) or any read error, the pipe is closed with
// that error BEFORE the multipart closing boundary is written, so Quark's atomic write discards
// the partial temp file.
func ZipEntry(ctx context.Context, client *quark.Client, zf *zip.File, opts Options) (Result, error) {
	rc, err := zf.Open()
	if err != nil {
		return Result{}, fmt.Errorf("open zip entry %q: %w", zf.Name, err)
	}

	timeout := ScaledTimeout(zf.UncompressedSize64, opts.MinBytesPerSec)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return streamReader(reqCtx, client, rc, opts)
}

func streamReader(ctx context.Context, client *quark.Client, src io.ReadCloser, opts Options) (Result, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	type copyOutcome struct {
		written int64
		err     error
	}
	copyDone := make(chan copyOutcome, 1)

	go func() {
		var out copyOutcome
		defer func() {
			_ = src.Close()
			copyDone <- out
		}()

		part, err := mw.CreateFormFile("files", opts.FileName)
		if err != nil {
			out.err = err
			_ = pw.CloseWithError(err)
			return
		}

		buf := make([]byte, defaultCopyBufSize)
		n, copyErr := io.CopyBuffer(part, src, buf)
		out.written = n
		if copyErr != nil {
			// Abort immediately WITHOUT calling mw.Close(), so no closing multipart boundary
			// is ever written to the HTTP request body.
			out.err = copyErr
			_ = pw.CloseWithError(copyErr)
			return
		}
		if closeErr := src.Close(); closeErr != nil {
			out.err = closeErr
			_ = pw.CloseWithError(closeErr)
			return
		}
		if err := mw.Close(); err != nil {
			out.err = err
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	apiPrefix := opts.APIPrefix
	if apiPrefix == "" {
		apiPrefix = "/api/v0"
	}
	endpoint := buildUploadURL(client.Host, apiPrefix, opts.RootDir, opts.Serial, opts.KeepBoth)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		_ = pr.CloseWithError(err)
		<-copyDone
		return Result{}, err
	}
	req.Header.Set("Content-Type", contentType)
	if client.Token != "" {
		req.Header.Set("Authorization", "Bearer "+client.Token)
	}

	hc := client.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, reqErr := hc.Do(req)
	_ = pr.Close()
	out := <-copyDone

	// Surface a reader/CRC error ahead of the transport error it induced.
	if out.err != nil {
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		return Result{}, out.err
	}
	if reqErr != nil {
		return Result{}, reqErr
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return Result{}, quark.ErrUnauthorized
	case http.StatusConflict:
		return Result{}, ErrConflict
	case http.StatusBadRequest:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Result{}, fmt.Errorf("%w: %s", ErrBadRequest, strings.TrimSpace(string(msg)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Result{}, fmt.Errorf("upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	landed := parseLandedPath(resp.Body, opts.RootDir, opts.FileName)
	return Result{
		LandedPath: landed,
		BytesSent:  out.written,
	}, nil
}

func buildUploadURL(host, apiPrefix, rootDir, serial string, keepBoth bool) string {
	base := strings.TrimRight(host, "/") + strings.TrimRight(apiPrefix, "/") + "/files/upload"
	trimmedRoot := strings.Trim(rootDir, "/")
	if trimmedRoot != "" {
		segs := strings.Split(trimmedRoot, "/")
		for i, s := range segs {
			segs[i] = url.PathEscape(s)
		}
		base += "/" + strings.Join(segs, "/")
	}
	q := url.Values{}
	if serial != "" {
		q.Set("serial", serial)
	}
	if keepBoth {
		q.Set("keepBoth", "true")
	}
	if len(q) > 0 {
		base += "?" + q.Encode()
	}
	return base
}

func parseLandedPath(body io.Reader, rootDir, fileName string) string {
	raw, _ := io.ReadAll(io.LimitReader(body, 64*1024))
	fallback := "/" + strings.TrimPrefix(path.Join(rootDir, fileName), "/")
	if len(bytesTrimSpace(raw)) == 0 {
		return fallback
	}

	var single struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
		Files []struct {
			Path string `json:"path"`
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &single); err == nil {
		if single.Path != "" {
			return ensureLeadingSlash(single.Path)
		}
		if len(single.Paths) > 0 && single.Paths[0] != "" {
			return ensureLeadingSlash(single.Paths[0])
		}
		if len(single.Files) > 0 {
			if single.Files[0].Path != "" {
				return ensureLeadingSlash(single.Files[0].Path)
			}
			if single.Files[0].Name != "" {
				return "/" + strings.TrimPrefix(path.Join(rootDir, single.Files[0].Name), "/")
			}
		}
	}
	return fallback
}

func ensureLeadingSlash(p string) string {
	if strings.HasPrefix(p, "/") {
		return p
	}
	return "/" + p
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
