package add

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/autobutler-org/quark-migrator/internal/manifest"
)

type zipItem struct {
	name string
	body []byte
}

func makeZip(t *testing.T, dir, filename string, items []zipItem) string {
	t.Helper()
	p := filepath.Join(dir, filename)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, it := range items {
		w, err := zw.Create(it.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(it.body); err != nil {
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

func TestAddSplitFolderDuplicatesRejectedAndNoop(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Part 1 and Part 3 (leaving gap at Part 2), with a split folder, a duplicate pair, and an unsafe .. entry.
	p1 := makeZip(t, dir, "takeout-20261104T000000Z-1-001.zip", []zipItem{
		{name: "Takeout/Drive/Taxes/2025.pdf", body: []byte("same-bytes-payload")},
		{name: "Takeout/Drive/Taxes/", body: nil}, // directory entry skipped
		{name: "Takeout/../escape.txt", body: []byte("evil")},
	})
	p3 := makeZip(t, dir, "takeout-20261104T000000Z-1-003.zip", []zipItem{
		{name: "Takeout/Drive/Taxes/2025(1).pdf", body: []byte("same-bytes-payload")},
		{name: "Takeout/Google Photos/IMG_1.jpg", body: []byte("photo")},
	})

	sum, err := Files(ctx, db, []string{p1, p3}, Options{Filesystem: "ext4"})
	if err != nil {
		t.Fatalf("AddFiles error: %v", err)
	}
	if sum.PartsAdded != 2 || sum.EntriesAdded != 3 {
		t.Fatalf("PartsAdded=%d EntriesAdded=%d, want 2 and 3", sum.PartsAdded, sum.EntriesAdded)
	}
	if len(sum.Rejected) != 1 || sum.Rejected[0].Name != "Takeout/../escape.txt" {
		t.Fatalf("expected 1 rejected .. entry, got %+v", sum.Rejected)
	}
	if sum.DuplicateGroups != 1 || sum.DuplicateBytes != int64(len("same-bytes-payload")) {
		t.Fatalf("duplicates = (%d, %d), want (1, %d)", sum.DuplicateGroups, sum.DuplicateBytes, len("same-bytes-payload"))
	}
	if len(sum.MissingParts[1]) != 1 || sum.MissingParts[1][0] != 2 {
		t.Fatalf("missing parts = %v, want group 1 missing [2]", sum.MissingParts)
	}
	if sum.Products["Drive"] != 2 || sum.Products["Google Photos"] != 1 {
		t.Fatalf("products = %v", sum.Products)
	}

	// Summary without verbose must not print personal filenames.
	var out bytes.Buffer
	WriteSummary(&out, sum, false)
	if strings.Contains(out.String(), "2025.pdf") || strings.Contains(out.String(), "escape.txt") {
		t.Fatalf("non-verbose summary leaked filenames:\n%s", out.String())
	}

	// Re-adding part 1 is a clean no-op.
	sum2, err := Files(ctx, db, []string{p1}, Options{Filesystem: "ext4"})
	if err != nil {
		t.Fatalf("re-add failed: %v", err)
	}
	if sum2.PartsAdded != 0 || sum2.PartsSkipped != 1 {
		t.Fatalf("re-add summary = (added=%d, skipped=%d), want (0, 1)", sum2.PartsAdded, sum2.PartsSkipped)
	}
}

func TestAddRefusesTruncatedPart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	bad := filepath.Join(dir, "takeout-20261104T000000Z-1-001.zip")
	if err := os.WriteFile(bad, []byte("PK\x03\x04truncated"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Files(ctx, db, []string{bad}, Options{}); err == nil {
		t.Fatal("expected error for truncated zip part, got nil")
	}
	parts, err := db.ListParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 0 {
		t.Fatalf("truncated part should not be recorded, got %d parts", len(parts))
	}
}

type countingReaderAt struct {
	r         io.ReaderAt
	bytesRead int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.bytesRead += int64(n)
	return n, err
}

func TestAddReadsNoFileData(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(dir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Create a zip with 2 MiB of incompressible-ish payload across files.
	bigPayload := bytes.Repeat([]byte("0123456789abcdef"), 128*1024) // 2 MiB
	zipPath := makeZip(t, dir, "takeout-20261104T000000Z-1-001.zip", []zipItem{
		{name: "Takeout/Drive/big.bin", body: bigPayload},
	})

	f, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}

	cr := &countingReaderAt{r: f}
	sum := Summary{Products: make(map[string]int), MissingParts: make(map[int][]int)}
	if err := ReaderAt(ctx, db, zipPath, cr, info.Size(), Options{}, &sum); err != nil {
		t.Fatal(err)
	}
	// Central directory + EOCD for 1 file is a few hundred bytes; payload is ~2 MiB.
	if cr.bytesRead > 64*1024 {
		t.Fatalf("AddReaderAt read %d bytes (should only read central directory, not file payload)", cr.bytesRead)
	}
}
