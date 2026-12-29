package classify

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/quark"
	"github.com/autobutler-org/quark-migrator/internal/upload"
)

func TestClassifyTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want Kind
	}{
		{"nil", nil, KindNone},
		{"401 unauthorized", quark.ErrUnauthorized, KindGlobalStop},
		{"401 http status", &HTTPStatusError{StatusCode: http.StatusUnauthorized}, KindGlobalStop},
		{"device not found sentinel", ErrDeviceNotFound, KindGlobalStop},
		{"404 device not found", &HTTPStatusError{StatusCode: http.StatusNotFound, Body: "device not found"}, KindGlobalStop},
		{"drive full", &DriveFullError{AvailableBytes: 100, NeededBytes: 500}, KindGlobalStop},
		{"507 insufficient storage", &HTTPStatusError{StatusCode: http.StatusInsufficientStorage}, KindGlobalStop},
		{"context canceled", context.Canceled, KindGlobalStop},
		{"502 bad gateway", &HTTPStatusError{StatusCode: http.StatusBadGateway}, KindGlobalTransient},
		{"503 service unavailable", &HTTPStatusError{StatusCode: http.StatusServiceUnavailable}, KindGlobalTransient},
		{"network error", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, KindGlobalTransient},
		{"zip checksum", fmt.Errorf("read: %w", zip.ErrChecksum), KindPerFile},
		{"400 bad request", fmt.Errorf("%w: bad filename", upload.ErrBadRequest), KindPerFile},
		{"400 http status", &HTTPStatusError{StatusCode: http.StatusBadRequest, Body: "invalid name"}, KindPerFile},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Classify(tc.err)
			if got.Kind != tc.want {
				t.Fatalf("Classify(%v) = %v, want %v (msg=%q)", tc.err, got.Kind, tc.want, got.Message)
			}
		})
	}
}

func TestBackoffWindowAndReset(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 0)
	b := &Backoff{
		MaxWindow: 10 * time.Second,
		Initial:   1 * time.Second,
		MaxDelay:  4 * time.Second,
		Now:       func() time.Time { return now },
	}

	d1, ok := b.Next()
	if !ok || d1 != 1*time.Second {
		t.Fatalf("attempt 1 = (%v, %v), want (1s, true)", d1, ok)
	}
	now = now.Add(d1)

	d2, ok := b.Next()
	if !ok || d2 != 2*time.Second {
		t.Fatalf("attempt 2 = (%v, %v), want (2s, true)", d2, ok)
	}
	now = now.Add(d2)

	// Reset simulates recovery during transient outage.
	b.Reset()
	d3, ok := b.Next()
	if !ok || d3 != 1*time.Second {
		t.Fatalf("after reset = (%v, %v), want (1s, true)", d3, ok)
	}

	// Advance past window -> stops retrying.
	now = now.Add(11 * time.Second)
	if _, ok := b.Next(); ok {
		t.Fatal("expected Backoff.Next to return false after MaxWindow elapsed")
	}
}
