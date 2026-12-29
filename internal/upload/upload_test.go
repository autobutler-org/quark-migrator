package upload

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/autobutler-org/quark-migrator/internal/quark"
)

func buildStoredZip(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{
		Name:   name,
		Method: zip.Store,
	}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadCorruptZipAbortsMidPart(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("A"), 128*1024)
	zipBytes := buildStoredZip(t, "Takeout/Drive/corrupt.bin", payload)

	// Flip a byte inside the stored payload so archive/zip detects a CRC-32 mismatch at EOF.
	idx := bytes.Index(zipBytes, bytes.Repeat([]byte("A"), 64))
	if idx < 0 {
		t.Fatal("could not locate payload in stored zip")
	}
	zipBytes[idx+10] ^= 0xff

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}

	var sawCompletePart atomic.Bool
	var sawPartReadErr atomic.Bool
	handlerDone := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		mr, err := r.MultipartReader()
		if err != nil {
			sawPartReadErr.Store(true)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				sawCompletePart.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			if err != nil {
				sawPartReadErr.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, err := io.Copy(io.Discard, part); err != nil {
				sawPartReadErr.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
	}))
	defer srv.Close()

	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}
	_, err = ZipEntry(context.Background(), client, zr.File[0], Options{
		RootDir:  "Google Drive",
		FileName: "corrupt.bin",
	})
	<-handlerDone
	if !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("ZipEntry err = %v, want zip.ErrChecksum", err)
	}
	if sawCompletePart.Load() {
		t.Fatal("server observed a complete multipart closing boundary for a corrupt zip entry")
	}
	if !sawPartReadErr.Load() {
		t.Fatal("server did not observe an unexpected EOF / read error inside the aborted part")
	}
}

func TestUploadSuccessConflictAndKeepBoth(t *testing.T) {
	t.Parallel()

	payload := []byte("hello quark world")
	zipBytes := buildStoredZip(t, "Takeout/Drive/hello.txt", payload)
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("overwrite") != "" {
			t.Errorf("upload unexpectedly sent overwrite query param")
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
		got, _ := io.ReadAll(part)
		if !bytes.Equal(got, payload) {
			t.Errorf("uploaded bytes = %q, want %q", got, payload)
		}
		if r.URL.Query().Get("keepBoth") == "true" {
			_ = json.NewEncoder(w).Encode(map[string]string{"path": "/Google Drive/hello (1).txt"})
			return
		}
		if calls == 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"path": "/Google Drive/hello.txt"})
	}))
	defer srv.Close()

	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}
	ctx := context.Background()

	// First call returns 409 -> ErrConflict.
	if _, err := ZipEntry(ctx, client, zr.File[0], Options{RootDir: "Google Drive", FileName: "hello.txt"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("first upload err = %v, want ErrConflict", err)
	}

	// Retry with KeepBoth: true returns Quark's numbered path.
	res, err := ZipEntry(ctx, client, zr.File[0], Options{RootDir: "Google Drive", FileName: "hello.txt", KeepBoth: true})
	if err != nil {
		t.Fatalf("keepBoth upload failed: %v", err)
	}
	if res.LandedPath != "/Google Drive/hello (1).txt" {
		t.Fatalf("LandedPath = %q, want /Google Drive/hello (1).txt", res.LandedPath)
	}
}

type zeroReader struct {
	remaining int64
}

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.remaining {
		p = p[:z.remaining]
	}
	clear(p)
	z.remaining -= int64(len(p))
	return len(p), nil
}

func (z *zeroReader) Close() error { return nil }

func TestUploadStreamingFlatMemory(t *testing.T) {
	t.Parallel()

	// Stream 128 MiB (500 MiB when -short is not set) and verify heap allocation stays flat.
	totalSize := int64(128 * 1024 * 1024)
	if !testing.Short() {
		totalSize = 500 * 1024 * 1024
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}
	res, err := streamReader(context.Background(), client, &zeroReader{remaining: totalSize}, Options{
		RootDir:  "Google Drive",
		FileName: "large.bin",
	})
	if err != nil {
		t.Fatalf("streaming upload failed: %v", err)
	}
	if res.BytesSent != totalSize {
		t.Fatalf("BytesSent = %d, want %d", res.BytesSent, totalSize)
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	var delta int64
	if after.HeapAlloc > before.HeapAlloc {
		delta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	if delta > 32*1024*1024 {
		t.Fatalf("heap grew by %d bytes while streaming %d bytes (expected flat memory)", delta, totalSize)
	}
}

// TestUploadIntegrationRealQuark proves against a live Quark server that a valid entry lands
// byte-identical and a corrupted zip entry leaves no file at the destination.
// Run via: QUARK_INTEGRATION_HOST=http://127.0.0.1:8080 QUARK_INTEGRATION_TOKEN=<tok> make test-integration
func TestUploadIntegrationRealQuark(t *testing.T) {
	host := strings.TrimSpace(os.Getenv("QUARK_INTEGRATION_HOST"))
	token := strings.TrimSpace(os.Getenv("QUARK_INTEGRATION_TOKEN"))
	if host == "" || token == "" {
		t.Skip("set QUARK_INTEGRATION_HOST and QUARK_INTEGRATION_TOKEN to run real-Quark upload integration test")
	}

	apiPrefix := os.Getenv("QUARK_INTEGRATION_API_PREFIX")
	if apiPrefix == "" {
		apiPrefix = "/api/v1"
	}

	client := &quark.Client{Host: host, Token: token, HTTPClient: &http.Client{}}
	ctx := context.Background()

	// 1. Valid entry lands byte-identical.
	goodPayload := []byte("quark-migrator-integration-good-payload-2026")
	goodZip := buildStoredZip(t, "Takeout/Drive/qm-good.txt", goodPayload)
	goodZR, err := zip.NewReader(bytes.NewReader(goodZip), int64(len(goodZip)))
	if err != nil {
		t.Fatal(err)
	}
	res, err := ZipEntry(ctx, client, goodZR.File[0], Options{
		RootDir:   "qm-integration-test",
		FileName:  "qm-good.txt",
		KeepBoth:  true,
		APIPrefix: apiPrefix,
	})
	if err != nil {
		t.Fatalf("real-Quark valid upload failed: %v", err)
	}
	if res.BytesSent != int64(len(goodPayload)) {
		t.Fatalf("BytesSent = %d, want %d", res.BytesSent, len(goodPayload))
	}

	// 2. Corrupted entry aborts mid-part and leaves NO file at the destination.
	badPayload := bytes.Repeat([]byte("Z"), 64*1024)
	badZip := buildStoredZip(t, "Takeout/Drive/qm-corrupt.bin", badPayload)
	idx := bytes.Index(badZip, bytes.Repeat([]byte("Z"), 64))
	badZip[idx+5] ^= 0xff
	badZR, err := zip.NewReader(bytes.NewReader(badZip), int64(len(badZip)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ZipEntry(ctx, client, badZR.File[0], Options{
		RootDir:   "qm-integration-test",
		FileName:  "qm-corrupt.bin",
		APIPrefix: apiPrefix,
	}); !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("real-Quark corrupt upload err = %v, want zip.ErrChecksum", err)
	}

	// Confirm qm-corrupt.bin does NOT exist on Quark.
	statReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(host, "/")+apiPrefix+"/files/stat?filePath=qm-integration-test/qm-corrupt.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	statReq.Header.Set("Authorization", "Bearer "+token)
	statResp, err := client.HTTPClient.Do(statReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = statResp.Body.Close()
	if statResp.StatusCode == http.StatusOK {
		t.Fatal("corrupt zip entry unexpectedly landed on Quark (HTTP 200 on stat)")
	}

	// Confirm qm-good.txt exists and downloads byte-identical.
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(host, "/")+apiPrefix+"/files/download?filePath=qm-integration-test/qm-good.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	dlReq.Header.Set("Authorization", "Bearer "+token)
	dlResp, err := client.HTTPClient.Do(dlReq)
	if err != nil {
		t.Fatal(err)
	}
	gotGood, err := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if dlResp.StatusCode != http.StatusOK || !bytes.Equal(gotGood, goodPayload) {
		t.Fatalf("downloaded good file = (status %d, %q), want (200, %q)", dlResp.StatusCode, string(gotGood), string(goodPayload))
	}
}
