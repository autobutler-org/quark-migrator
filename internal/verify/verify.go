// Package verify checks that every migrated Takeout entry is present and intact
// in Quark, reports missing parts, and lists local parts safe to delete.
package verify

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/autobutler-org/quark-migrator/internal/manifest"
	"github.com/autobutler-org/quark-migrator/internal/quark"
)

// Options configures a verify run.
type Options struct {
	Serial        string
	Deep          bool
	ExpectedParts int // --parts N: check that parts 001..N exist per group
	Jobs          int
	StateDir      string
}

// Problem describes one discrepancy detected during verification.
type Problem struct {
	Path   string
	Reason string
}

// Report summarizes all five verification checks.
type Report struct {
	TotalFiles      int
	TotalBytes      int64
	VerifiedFiles   int
	RenamedFiles    int
	FailedFiles     int
	MissingInQuark  []Problem
	SizeMismatches  []Problem
	CRCMismatches   []Problem
	MissingParts    map[int][]int
	SafeToDelete    []string
	FullReportPath  string
}

// HasProblems reports whether any check found missing, failed, mismatched, or incomplete data.
func (r Report) HasProblems() bool {
	if r.FailedFiles > 0 || len(r.MissingInQuark) > 0 || len(r.SizeMismatches) > 0 || len(r.CRCMismatches) > 0 {
		return true
	}
	for _, m := range r.MissingParts {
		if len(m) > 0 {
			return true
		}
	}
	return false
}

// Run executes the five ADR 0001 section 8 verification checks against client and db.
// Without --deep, passing entries are checked for presence and size via StatFile (and stay
// landed/dated); with --deep, every landed/dated file is streamed back to verify its CRC-32
// and promoted to verified in the manifest.
func Run(ctx context.Context, db *manifest.DB, client *quark.Client, opts Options) (Report, error) {
	if opts.Jobs <= 0 {
		opts.Jobs = 4
	}
	serial := opts.Serial
	if serial == "" {
		saved, err := db.GetMeta(ctx, "serial")
		if err != nil {
			return Report{}, err
		}
		serial = saved
	}

	rep := Report{
		MissingParts:   make(map[int][]int),
		FullReportPath: filepath.Join(opts.StateDir, "report.txt"),
	}

	parts, err := db.ListParts(ctx)
	if err != nil {
		return rep, err
	}

	// Check 4: part completeness (001..N when ExpectedParts > 0, or gaps up to max seen).
	byGroup := make(map[int]map[int]bool)
	maxByGroup := make(map[int]int)
	for _, p := range parts {
		if p.PartIndex <= 0 {
			continue
		}
		if byGroup[p.GroupNum] == nil {
			byGroup[p.GroupNum] = make(map[int]bool)
		}
		byGroup[p.GroupNum][p.PartIndex] = true
		if p.PartIndex > maxByGroup[p.GroupNum] {
			maxByGroup[p.GroupNum] = p.PartIndex
		}
	}
	for g, present := range byGroup {
		limit := maxByGroup[g]
		if opts.ExpectedParts > limit {
			limit = opts.ExpectedParts
		}
		for i := 1; i <= limit; i++ {
			if !present[i] {
				rep.MissingParts[g] = append(rep.MissingParts[g], i)
			}
		}
	}

	// Collect all unique entries across all parts.
	allEntries := make(map[int64]manifest.Entry)
	partEntries := make(map[int64][]manifest.Entry, len(parts))
	for _, p := range parts {
		es, err := db.EntriesByPart(ctx, p.ID)
		if err != nil {
			return rep, err
		}
		partEntries[p.ID] = es
		for _, e := range es {
			allEntries[e.ID] = e
		}
	}

	var toCheck []manifest.Entry
	for _, e := range allEntries {
		rep.TotalFiles++
		rep.TotalBytes += e.Size
		if e.LandedPath != "" && e.DestPath != "" && e.LandedPath != e.DestPath {
			rep.RenamedFiles++
		}
		switch e.State {
		case manifest.StateVerified:
			rep.VerifiedFiles++
			if !opts.Deep {
				toCheck = append(toCheck, e)
			}
		case manifest.StateLanded, manifest.StateDated:
			toCheck = append(toCheck, e)
		case manifest.StateFailed:
			rep.FailedFiles++
		default:
			// pending / sending are not landed yet
		}
	}

	// Checks 2 & 3: verify presence, size, and (with --deep) streaming CRC-32 concurrently.
	passed := make(map[int64]bool, len(allEntries))
	for _, e := range allEntries {
		if e.State == manifest.StateVerified && opts.Deep {
			passed[e.ID] = true
		}
	}

	var mu sync.Mutex
	var firstErr error
	jobsCh := make(chan manifest.Entry)
	var wg sync.WaitGroup

	for i := 0; i < opts.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range jobsCh {
				if ctx.Err() != nil {
					return
				}
				lp := e.LandedPath
				if lp == "" {
					lp = e.DestPath
				}
				st, err := client.StatFile(ctx, lp, serial)
				if err != nil {
					if errors.Is(err, quark.ErrUnauthorized) {
						mu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						mu.Unlock()
						return
					}
					mu.Lock()
					rep.MissingInQuark = append(rep.MissingInQuark, Problem{Path: lp, Reason: err.Error()})
					mu.Unlock()
					continue
				}
				if st.Size != e.Size {
					mu.Lock()
					rep.SizeMismatches = append(rep.SizeMismatches, Problem{
						Path:   lp,
						Reason: fmt.Sprintf("expected %d bytes, Quark has %d bytes", e.Size, st.Size),
					})
					mu.Unlock()
					continue
				}
				if opts.Deep {
					crcOK, crcErr := verifyStreamCRC(ctx, client, lp, serial, e.Size, e.CRC32)
					if crcErr != nil {
						if errors.Is(crcErr, quark.ErrUnauthorized) {
							mu.Lock()
							if firstErr == nil {
								firstErr = crcErr
							}
							mu.Unlock()
							return
						}
						mu.Lock()
						rep.CRCMismatches = append(rep.CRCMismatches, Problem{Path: lp, Reason: crcErr.Error()})
						mu.Unlock()
						continue
					}
					if !crcOK {
						mu.Lock()
						rep.CRCMismatches = append(rep.CRCMismatches, Problem{
							Path:   lp,
							Reason: fmt.Sprintf("CRC-32 mismatch (expected %08x)", e.CRC32),
						})
						mu.Unlock()
						continue
					}
					if e.State == manifest.StateLanded || e.State == manifest.StateDated {
						_ = db.Transition(ctx, e.ID, manifest.StateVerified, manifest.TransitionUpdate{})
					}
				}
				mu.Lock()
				passed[e.ID] = true
				if e.State != manifest.StateVerified {
					rep.VerifiedFiles++
				}
				mu.Unlock()
			}
		}()
	}

feedLoop:
	for _, e := range toCheck {
		select {
		case <-ctx.Done():
			break feedLoop
		case jobsCh <- e:
		}
	}
	close(jobsCh)
	wg.Wait()

	if firstErr != nil {
		return rep, firstErr
	}

	// Check 5: list parts whose every entry passed verification (never delete them).
	for _, p := range parts {
		es := partEntries[p.ID]
		if len(es) == 0 {
			continue
		}
		allOK := true
		for _, e := range es {
			if !passed[e.ID] {
				allOK = false
				break
			}
		}
		if allOK {
			rep.SafeToDelete = append(rep.SafeToDelete, p.Path)
		}
	}
	sort.Strings(rep.SafeToDelete)

	if opts.StateDir != "" {
		if err := writeReportFile(rep.FullReportPath, rep); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func verifyStreamCRC(ctx context.Context, client *quark.Client, filePath, serial string, wantSize int64, wantCRC uint32) (bool, error) {
	rc, err := client.DownloadFile(ctx, filePath, serial)
	if err != nil {
		return false, err
	}
	defer func() { _ = rc.Close() }()

	h := crc32.NewIEEE()
	n, err := io.Copy(h, rc)
	if err != nil {
		return false, err
	}
	return n == wantSize && h.Sum32() == wantCRC, nil
}

func writeReportFile(dst string, rep Report) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	var b strings.Builder
	WriteSummary(&b, rep)
	if len(rep.MissingInQuark) > 0 {
		b.WriteString("\nMissing in Quark:\n")
		for _, p := range rep.MissingInQuark {
			fmt.Fprintf(&b, "  %s: %s\n", p.Path, p.Reason)
		}
	}
	if len(rep.SizeMismatches) > 0 {
		b.WriteString("\nSize mismatches:\n")
		for _, p := range rep.SizeMismatches {
			fmt.Fprintf(&b, "  %s: %s\n", p.Path, p.Reason)
		}
	}
	if len(rep.CRCMismatches) > 0 {
		b.WriteString("\nCRC-32 mismatches:\n")
		for _, p := range rep.CRCMismatches {
			fmt.Fprintf(&b, "  %s: %s\n", p.Path, p.Reason)
		}
	}
	return os.WriteFile(dst, []byte(b.String()), 0o600)
}

// WriteSummary writes a human-readable verification summary to w.
func WriteSummary(w io.Writer, rep Report) {
	_, _ = fmt.Fprintf(w, "Files: %d (%d bytes)\n", rep.TotalFiles, rep.TotalBytes)
	_, _ = fmt.Fprintf(w, "Verified: %d, Renamed: %d, Failed: %d\n", rep.VerifiedFiles, rep.RenamedFiles, rep.FailedFiles)
	_, _ = fmt.Fprintf(w, "Problems: missing=%d size_mismatch=%d crc_mismatch=%d\n",
		len(rep.MissingInQuark), len(rep.SizeMismatches), len(rep.CRCMismatches))
	if len(rep.MissingParts) > 0 {
		groups := make([]int, 0, len(rep.MissingParts))
		for g := range rep.MissingParts {
			groups = append(groups, g)
		}
		sort.Ints(groups)
		for _, g := range groups {
			_, _ = fmt.Fprintf(w, "Missing parts (group %d): %v\n", g, rep.MissingParts[g])
		}
	}
	_, _ = fmt.Fprintf(w, "Safe to delete (%d parts):\n", len(rep.SafeToDelete))
	for _, p := range rep.SafeToDelete {
		_, _ = fmt.Fprintf(w, "  %s\n", p)
	}
	if rep.FullReportPath != "" {
		_, _ = fmt.Fprintf(w, "Full report: %s\n", rep.FullReportPath)
	}
}
