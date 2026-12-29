package verify

import (
	"context"
	"encoding/json"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/manifest"
	"github.com/autobutler-org/quark-migrator/internal/quark"
)

func TestVerifyChecksDeletedSizeMismatchByteFlipMissingPartAndSafeToDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	stateDir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(stateDir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Register parts 1, 2, 3, 5 (missing part 4 out of 5).
	p1, _, _ := db.AddPart(ctx, manifest.Part{Path: "takeout-20261104T000000Z-1-001.zip", GroupNum: 1, PartIndex: 1, Size: 100, CentralDirSHA256: "s1"})
	p2, _, _ := db.AddPart(ctx, manifest.Part{Path: "takeout-20261104T000000Z-1-002.zip", GroupNum: 1, PartIndex: 2, Size: 100, CentralDirSHA256: "s2"})
	p3, _, _ := db.AddPart(ctx, manifest.Part{Path: "takeout-20261104T000000Z-1-003.zip", GroupNum: 1, PartIndex: 3, Size: 100, CentralDirSHA256: "s3"})
	p5, _, _ := db.AddPart(ctx, manifest.Part{Path: "takeout-20261104T000000Z-1-005.zip", GroupNum: 1, PartIndex: 5, Size: 100, CentralDirSHA256: "s5"})

	goodData := []byte("intact-payload")
	flipOrig := []byte("12345678")
	flipCorrupt := []byte("12345679") // equal size, 1-byte flip
	sizeOrig := []byte("ten-bytes!")

	addLanded := func(partID int64, name, dest string, data []byte) int64 {
		id, _, err := db.AddEntry(ctx, manifest.Entry{
			PartID: partID, Name: name, Size: int64(len(data)), CRC32: crc32.ChecksumIEEE(data),
			ZipTime: time.Now().UTC(), DestPath: dest,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Transition(ctx, id, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true})
		_ = db.Transition(ctx, id, manifest.StateLanded, manifest.TransitionUpdate{LandedPath: dest})
		return id
	}

	// Part 1: completely intact -> MUST be listed safe to delete.
	addLanded(p1, "Takeout/Drive/good.txt", "/Google Drive/good.txt", goodData)
	// Part 2: deleted in Quark + size mismatch -> NOT safe to delete.
	addLanded(p2, "Takeout/Drive/deleted.txt", "/Google Drive/deleted.txt", []byte("gone"))
	addLanded(p2, "Takeout/Drive/resized.txt", "/Google Drive/resized.txt", sizeOrig)
	// Part 3: equal-size byte flip -> caught by --deep -> NOT safe to delete.
	addLanded(p3, "Takeout/Drive/flipped.txt", "/Google Drive/flipped.txt", flipOrig)
	// Part 5: one failed entry -> NOT safe to delete.
	failID, _, _ := db.AddEntry(ctx, manifest.Entry{PartID: p5, Name: "Takeout/Drive/bad.txt", Size: 5, CRC32: 1, DestPath: "/Google Drive/bad.txt"})
	_ = db.Transition(ctx, failID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true})
	_ = db.Transition(ctx, failID, manifest.StateFailed, manifest.TransitionUpdate{LastError: "crc"})

	var mu sync.Mutex
	files := map[string][]byte{
		"/Google Drive/good.txt":    goodData,
		"/Google Drive/resized.txt": []byte("short"),
		"/Google Drive/flipped.txt": flipCorrupt,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		mu.Lock()
		data, ok := files[p]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/api/v0/files/stat" {
			_ = json.NewEncoder(w).Encode(quark.FileEntry{Path: p, Size: int64(len(data))})
			return
		}
		if r.URL.Path == "/api/v0/files/download" {
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := &quark.Client{Host: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	rep, err := Run(ctx, db, client, Options{
		Serial:        "USB1",
		Deep:          true,
		ExpectedParts: 5,
		Jobs:          2,
		StateDir:      stateDir,
	})
	if err != nil {
		t.Fatalf("verify.Run failed: %v", err)
	}
	if len(rep.MissingInQuark) != 1 || rep.MissingInQuark[0].Path != "/Google Drive/deleted.txt" {
		t.Fatalf("MissingInQuark = %+v, want deleted.txt", rep.MissingInQuark)
	}
	if len(rep.SizeMismatches) != 1 || rep.SizeMismatches[0].Path != "/Google Drive/resized.txt" {
		t.Fatalf("SizeMismatches = %+v, want resized.txt", rep.SizeMismatches)
	}
	if len(rep.CRCMismatches) != 1 || rep.CRCMismatches[0].Path != "/Google Drive/flipped.txt" {
		t.Fatalf("CRCMismatches = %+v, want flipped.txt", rep.CRCMismatches)
	}
	if len(rep.MissingParts[1]) != 1 || rep.MissingParts[1][0] != 4 {
		t.Fatalf("MissingParts = %v, want group 1 missing [4]", rep.MissingParts)
	}
	if len(rep.SafeToDelete) != 1 || rep.SafeToDelete[0] != "takeout-20261104T000000Z-1-001.zip" {
		t.Fatalf("SafeToDelete = %v, want only part 001", rep.SafeToDelete)
	}
	if _, err := os.Stat(rep.FullReportPath); err != nil {
		t.Fatalf("expected full report file at %s: %v", rep.FullReportPath, err)
	}
}
