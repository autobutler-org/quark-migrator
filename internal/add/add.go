// Package add reads Google Takeout zip central directories into the manifest
// without reading file data and produces a migration summary report.
package add

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/autobutler-org/quark-migrator/internal/layout"
	"github.com/autobutler-org/quark-migrator/internal/manifest"
)

// Options configures adding Takeout parts.
type Options struct {
	DriveTo    string
	Filesystem string
	Verbose    bool
}

// RejectedEntry records an unsafe archive path that was skipped.
type RejectedEntry struct {
	PartPath string
	Name     string
	Reason   string
}

// Summary holds aggregate statistics after adding one or more parts.
type Summary struct {
	PartsAdded      int
	PartsSkipped    int
	EntriesAdded    int
	EntriesSkipped  int
	TotalFiles      int
	TotalBytes      int64
	Products        map[string]int
	DuplicateGroups int
	DuplicateBytes  int64
	ReplacedCount   int
	ReplacedPaths   []string
	Rejected        []RejectedEntry
	MissingParts    map[int][]int
}

// Files opens each zip path, reads only its central directory, records valid entries
// in db, and returns the aggregate summary.
func Files(ctx context.Context, db *manifest.DB, paths []string, opts Options) (Summary, error) {
	sum := Summary{
		Products:     make(map[string]int),
		MissingParts: make(map[int][]int),
	}

	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return sum, fmt.Errorf("open part %q: %w", p, err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return sum, fmt.Errorf("stat part %q: %w", p, err)
		}
		err = ReaderAt(ctx, db, p, f, info.Size(), opts, &sum)
		_ = f.Close()
		if err != nil {
			return sum, err
		}
	}

	if err := populateGlobalSummary(ctx, db, opts, &sum); err != nil {
		return sum, err
	}
	return sum, nil
}

// ReaderAt parses one zip central directory from r and records its part and entries in db.
// It never opens individual zip entries, so no file payload bytes are read.
func ReaderAt(
	ctx context.Context,
	db *manifest.DB,
	partPath string,
	r io.ReaderAt,
	size int64,
	opts Options,
	sum *Summary,
) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("invalid zip part %q: %w", partPath, err)
	}

	digest := centralDirDigest(zr.File)
	groupNum, partIdx, _ := manifest.ParsePartFilename(partPath)

	partID, created, err := db.AddPart(ctx, manifest.Part{
		Path:             partPath,
		GroupNum:         groupNum,
		PartIndex:        partIdx,
		Size:             size,
		CentralDirSHA256: digest,
	})
	if err != nil {
		return fmt.Errorf("record part %q: %w", partPath, err)
	}
	if !created {
		sum.PartsSkipped++
		return nil
	}
	sum.PartsAdded++

	layoutOpts := layout.Options{
		DriveTo:    opts.DriveTo,
		Filesystem: opts.Filesystem,
	}

	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		if err := layout.ValidateTakeoutPath(f.Name); err != nil {
			sum.Rejected = append(sum.Rejected, RejectedEntry{
				PartPath: partPath,
				Name:     f.Name,
				Reason:   err.Error(),
			})
			continue
		}
		mapped, err := layout.MapPath(f.Name, layoutOpts)
		if err != nil {
			sum.Rejected = append(sum.Rejected, RejectedEntry{
				PartPath: partPath,
				Name:     f.Name,
				Reason:   err.Error(),
			})
			continue
		}

		_, added, err := db.AddEntry(ctx, manifest.Entry{
			PartID:   partID,
			Name:     f.Name,
			Size:     int64(f.UncompressedSize64),
			CRC32:    f.CRC32,
			ZipTime:  f.Modified.UTC(),
			DestPath: mapped.DestPath,
			State:    manifest.StatePending,
		})
		if err != nil {
			return fmt.Errorf("record entry %q from %q: %w", f.Name, partPath, err)
		}
		if added {
			sum.EntriesAdded++
		} else {
			sum.EntriesSkipped++
		}
	}
	return nil
}

func centralDirDigest(files []*zip.File) string {
	h := sha256.New()
	var buf [20]byte
	for _, f := range files {
		_, _ = h.Write([]byte(f.Name))
		_, _ = h.Write([]byte{0})
		binary.LittleEndian.PutUint64(buf[0:8], f.UncompressedSize64)
		binary.LittleEndian.PutUint32(buf[8:12], f.CRC32)
		binary.LittleEndian.PutUint64(buf[12:20], uint64(f.Modified.UTC().Unix()))
		_, _ = h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

type dupKey struct {
	size  int64
	crc32 uint32
}

func populateGlobalSummary(ctx context.Context, db *manifest.DB, opts Options, sum *Summary) error {
	parts, err := db.ListParts(ctx)
	if err != nil {
		return err
	}

	// Track part numbering gaps per <n> group.
	byGroup := make(map[int]map[int]bool)
	maxByGroup := make(map[int]int)
	seenEntries := make(map[int64]manifest.Entry)

	for _, p := range parts {
		if p.PartIndex > 0 {
			if byGroup[p.GroupNum] == nil {
				byGroup[p.GroupNum] = make(map[int]bool)
			}
			byGroup[p.GroupNum][p.PartIndex] = true
			if p.PartIndex > maxByGroup[p.GroupNum] {
				maxByGroup[p.GroupNum] = p.PartIndex
			}
		}
		entries, err := db.EntriesByPart(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range entries {
			seenEntries[e.ID] = e
		}
	}

	for g, present := range byGroup {
		for i := 1; i <= maxByGroup[g]; i++ {
			if !present[i] {
				sum.MissingParts[g] = append(sum.MissingParts[g], i)
			}
		}
	}

	layoutOpts := layout.Options{
		DriveTo:    opts.DriveTo,
		Filesystem: opts.Filesystem,
	}
	dupCounts := make(map[dupKey]int)
	var mappings []layout.Mapping

	for _, e := range seenEntries {
		sum.TotalFiles++
		sum.TotalBytes += e.Size
		sum.Products[productName(e.Name)]++
		dupCounts[dupKey{size: e.Size, crc32: e.CRC32}]++

		if m, err := layout.MapPath(e.Name, layoutOpts); err == nil {
			mappings = append(mappings, m)
		}
	}

	for k, n := range dupCounts {
		if n > 1 {
			sum.DuplicateGroups++
			sum.DuplicateBytes += k.size * int64(n-1)
		}
	}

	resolved := layout.ResolveCollisions(mappings, opts.Filesystem)
	for _, m := range resolved {
		if m.Replaced {
			sum.ReplacedCount++
			if opts.Verbose {
				sum.ReplacedPaths = append(sum.ReplacedPaths, fmt.Sprintf("%s -> %s", m.SourcePath, m.DestPath))
			}
		}
	}
	sort.Strings(sum.ReplacedPaths)
	return nil
}

func productName(takeoutPath string) string {
	if !strings.HasPrefix(takeoutPath, "Takeout/") {
		return "(root)"
	}
	rest := strings.TrimPrefix(takeoutPath, "Takeout/")
	if idx := strings.IndexByte(rest, '/'); idx > 0 {
		return rest[:idx]
	}
	return "(root)"
}

// WriteSummary formats sum for human-readable CLI output. Personal file paths are omitted
// unless verbose is true.
func WriteSummary(w io.Writer, sum Summary, verbose bool) {
	_, _ = fmt.Fprintf(w, "Parts added: %d (skipped: %d)\n", sum.PartsAdded, sum.PartsSkipped)
	_, _ = fmt.Fprintf(w, "Entries added: %d (already recorded: %d)\n", sum.EntriesAdded, sum.EntriesSkipped)
	_, _ = fmt.Fprintf(w, "Manifest total: %d files, %d bytes\n", sum.TotalFiles, sum.TotalBytes)

	if len(sum.Products) > 0 {
		names := make([]string, 0, len(sum.Products))
		for k := range sum.Products {
			names = append(names, k)
		}
		sort.Strings(names)
		_, _ = fmt.Fprintln(w, "Products:")
		for _, name := range names {
			_, _ = fmt.Fprintf(w, "  %s: %d files\n", name, sum.Products[name])
		}
	}

	_, _ = fmt.Fprintf(w, "Duplicates: %d groups (%d extra bytes)\n", sum.DuplicateGroups, sum.DuplicateBytes)
	_, _ = fmt.Fprintf(w, "Names needing replacement: %d\n", sum.ReplacedCount)
	if verbose {
		for _, r := range sum.ReplacedPaths {
			_, _ = fmt.Fprintf(w, "  %s\n", r)
		}
	}

	if len(sum.Rejected) > 0 {
		_, _ = fmt.Fprintf(w, "Rejected unsafe entries: %d\n", len(sum.Rejected))
		if verbose {
			for _, rej := range sum.Rejected {
				_, _ = fmt.Fprintf(w, "  %s (%s): %s\n", rej.PartPath, rej.Name, rej.Reason)
			}
		}
	}

	if len(sum.MissingParts) > 0 {
		groups := make([]int, 0, len(sum.MissingParts))
		for g := range sum.MissingParts {
			groups = append(groups, g)
		}
		sort.Ints(groups)
		for _, g := range groups {
			_, _ = fmt.Fprintf(w, "Missing part numbers in group %d: %v\n", g, sum.MissingParts[g])
		}
	}
}
