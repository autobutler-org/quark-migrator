package runner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/add"
	"github.com/autobutler-org/quark-migrator/internal/classify"
	"github.com/autobutler-org/quark-migrator/internal/manifest"
	"github.com/autobutler-org/quark-migrator/internal/quark"
)

type fakeQuark struct {
	mu           sync.Mutex
	files        map[string][]byte
	modTimes     map[string]string
	devices      []quark.Device
	failAuth     atomic.Bool
	fail503Count atomic.Int32
	noModTime    atomic.Bool
	mutated      atomic.Bool
	uploadDelay  atomic.Int64
}

func newFakeQuark() *fakeQuark {
	return &fakeQuark{
		files:    make(map[string][]byte),
		modTimes: make(map[string]string),
		devices: []quark.Device{
			{Serial: "USB1", Filesystem: "ext4", AvailableBytes: 10 * 1024 * 1024 * 1024},
		},
	}
}

func (f *fakeQuark) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.failAuth.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/storage/devices/status":
			f.mu.Lock()
			devs := append([]quark.Device(nil), f.devices...)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": devs})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/files/stat":
			p := r.URL.Query().Get("path")
			f.mu.Lock()
			data, ok := f.files[p]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(quark.FileEntry{Path: p, Size: int64(len(data))})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/files/download":
			p := r.URL.Query().Get("path")
			f.mu.Lock()
			data, ok := f.files[p]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v0/files/upload"):
			f.mutated.Store(true)
			if f.fail503Count.Add(-1) >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if d := time.Duration(f.uploadDelay.Load()); d > 0 {
				time.Sleep(d)
			}
			mr, err := r.MultipartReader()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			part, err := mr.NextPart()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(part)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rootDir := strings.TrimPrefix(r.URL.Path, "/api/v0/files/upload")
			rootDir = strings.Trim(rootDir, "/")
			dest := "/" + part.FileName()
			if rootDir != "" {
				dest = "/" + rootDir + "/" + part.FileName()
			}

			f.mu.Lock()
			defer f.mu.Unlock()
			if _, exists := f.files[dest]; exists {
				if r.URL.Query().Get("keepBoth") != "true" {
					w.WriteHeader(http.StatusConflict)
					return
				}
				dest = dest + " (1)"
			}
			f.files[dest] = body
			_ = json.NewEncoder(w).Encode(map[string]string{"path": dest})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v0/files/modified-time":
			f.mutated.Store(true)
			if f.noModTime.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var req struct {
				Path    string `json:"path"`
				ModTime string `json:"modTime"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.mu.Lock()
			f.modTimes[req.Path] = req.ModTime
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func writeTestPart(t *testing.T, dir, name string, entries map[string][]byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for k, v := range entries {
		hdr := &zip.FileHeader{Name: k, Method: zip.Deflate, Modified: time.Date(2023, 3, 15, 10, 30, 0, 0, time.UTC)}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunKillMidRunAndResumeNoDuplicates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	entries := make(map[string][]byte)
	for i := 0; i < 12; i++ {
		entries[fmt.Sprintf("Takeout/Drive/file-%02d.txt", i)] = []byte(fmt.Sprintf("payload-%02d", i))
	}
	part := writeTestPart(t, dir, "takeout-20261104T000000Z-1-001.zip", entries)
	if _, err := add.Files(ctx, db, []string{part}, add.Options{Filesystem: "ext4"}); err != nil {
		t.Fatal(err)
	}

	fq := newFakeQuark()
	fq.uploadDelay.Store(int64(15 * time.Millisecond))
	srv := httptest.NewServer(fq.handler(t))
	defer srv.Close()
	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	// First run: cancel mid-run.
	cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	_, _ = Run(cancelCtx, db, client, Options{Serial: "USB1", Jobs: 2})

	// Second run: resume to completion.
	fq.uploadDelay.Store(0)
	sum, err := Run(ctx, db, client, Options{Serial: "USB1", Jobs: 4})
	if err != nil {
		t.Fatalf("resume Run failed: %v", err)
	}
	if sum.ExitCode() != 0 {
		t.Fatalf("ExitCode = %d, want 0 (sum=%+v)", sum.ExitCode(), sum)
	}

	fq.mu.Lock()
	gotFiles := len(fq.files)
	fq.mu.Unlock()
	if gotFiles != 12 {
		t.Fatalf("fake Quark has %d files, want exactly 12 (no duplicates)", gotFiles)
	}
	counts, err := db.StateCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[manifest.StateDated] != 12 {
		t.Fatalf("dated count = %d, want 12 (counts=%v)", counts[manifest.StateDated], counts)
	}
}

func TestRun409SameSizeDifferentContentUsesKeepBoth(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	part := writeTestPart(t, dir, "takeout-20261104T000000Z-1-001.zip", map[string][]byte{
		"Takeout/Drive/doc.txt": []byte("AAAA"),
	})
	if _, err := add.Files(ctx, db, []string{part}, add.Options{Filesystem: "ext4"}); err != nil {
		t.Fatal(err)
	}

	fq := newFakeQuark()
	// Pre-populate destination with SAME size (4 bytes) but DIFFERENT content.
	fq.files["/Google Drive/doc.txt"] = []byte("BBBB")
	srv := httptest.NewServer(fq.handler(t))
	defer srv.Close()
	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	sum, err := Run(ctx, db, client, Options{Serial: "USB1", Jobs: 1})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.Landed != 1 {
		t.Fatalf("Landed = %d, want 1", sum.Landed)
	}
	if string(fq.files["/Google Drive/doc.txt (1)"]) != "AAAA" {
		t.Fatalf("expected keepBoth file with content AAAA, got files=%v", fq.files)
	}
}

func TestRunDryRunMakesNoMutatingRequests(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	part := writeTestPart(t, dir, "takeout-20261104T000000Z-1-001.zip", map[string][]byte{
		"Takeout/Drive/a.txt": []byte("hello"),
	})
	if _, err := add.Files(ctx, db, []string{part}, add.Options{Filesystem: "ext4"}); err != nil {
		t.Fatal(err)
	}

	fq := newFakeQuark()
	srv := httptest.NewServer(fq.handler(t))
	defer srv.Close()
	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	sum, err := Run(ctx, db, client, Options{Serial: "USB1", DryRun: true})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if fq.mutated.Load() {
		t.Fatal("DryRun sent a mutating request")
	}
	if sum.SkippedDryRun != 1 {
		t.Fatalf("SkippedDryRun = %d, want 1", sum.SkippedDryRun)
	}
}

func TestRun401GlobalStopLeavesRemainingPending(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	part := writeTestPart(t, dir, "takeout-20261104T000000Z-1-001.zip", map[string][]byte{
		"Takeout/Drive/a.txt": []byte("1"),
		"Takeout/Drive/b.txt": []byte("2"),
	})
	if _, err := add.Files(ctx, db, []string{part}, add.Options{Filesystem: "ext4"}); err != nil {
		t.Fatal(err)
	}

	fq := newFakeQuark()
	srv := httptest.NewServer(fq.handler(t))
	defer srv.Close()
	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	// Let device status succeed, then flip 401 before uploads.
	fq.failAuth.Store(true)
	sum, err := Run(ctx, db, client, Options{Serial: "USB1", Jobs: 1})
	if !errors.Is(err, quark.ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if sum.ExitCode() != classify.ExitGlobalError {
		t.Fatalf("ExitCode = %d, want %d", sum.ExitCode(), classify.ExitGlobalError)
	}
	counts, _ := db.StateCounts(ctx)
	if counts[manifest.StateFailed] != 0 || counts[manifest.StatePending] != 2 {
		t.Fatalf("expected all entries to stay pending on 401, got counts=%v", counts)
	}
}

func TestRunModTimeDegradesGracefullyAndBackfills(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	part := writeTestPart(t, dir, "takeout-20261104T000000Z-1-001.zip", map[string][]byte{
		"Takeout/Drive/photo.jpg": []byte("img"),
	})
	if _, err := add.Files(ctx, db, []string{part}, add.Options{Filesystem: "ext4"}); err != nil {
		t.Fatal(err)
	}

	fq := newFakeQuark()
	fq.noModTime.Store(true)
	srv := httptest.NewServer(fq.handler(t))
	defer srv.Close()
	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	// First run: Quark returns 404 for modified-time -> entry stays landed, single warning, exit 0.
	sum1, err := Run(ctx, db, client, Options{Serial: "USB1", Jobs: 1, ZipTZ: "America/New_York"})
	if err != nil || !sum1.ModTimeDisabled || sum1.Landed != 1 {
		t.Fatalf("run 1 = (%+v, %v)", sum1, err)
	}
	counts1, _ := db.StateCounts(ctx)
	if counts1[manifest.StateLanded] != 1 {
		t.Fatalf("expected 1 landed entry, got %v", counts1)
	}

	// Second run: Quark now supports modified-time -> backfill sweep moves landed -> dated with --zip-tz.
	fq.noModTime.Store(false)
	sum2, err := Run(ctx, db, client, Options{Serial: "USB1", Jobs: 1})
	if err != nil || sum2.Dated != 1 {
		t.Fatalf("run 2 backfill = (%+v, %v)", sum2, err)
	}
	if fq.modTimes["/Google Drive/photo.jpg"] == "" {
		t.Fatalf("expected modTime to be applied during backfill sweep")
	}
}
