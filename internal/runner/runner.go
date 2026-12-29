// Package runner executes resumable, concurrent Google Takeout migrations
// against Quark with free-space checks, 409 CRC-32 resolution, failure
// classification, and zip modification-time application.
package runner

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/classify"
	"github.com/autobutler-org/quark-migrator/internal/layout"
	"github.com/autobutler-org/quark-migrator/internal/manifest"
	"github.com/autobutler-org/quark-migrator/internal/quark"
	"github.com/autobutler-org/quark-migrator/internal/upload"
)

const (
	defaultJobs      = 4
	freeSpaceMargin  = 16 * 1024 * 1024 // 16 MiB headroom
	defaultZipTZName = "UTC"
)

// Options configures a migration run.
type Options struct {
	Serial       string
	DriveTo      string
	Jobs         int
	DryRun       bool
	ZipTZ        string
	APIPrefix    string
	Backoff      *classify.Backoff
	Stdout       io.Writer
	Stderr       io.Writer
	SkipFreeSpec bool // optional test override
}

// Summary reports the outcome of a run invocation.
type Summary struct {
	Landed          int
	Dated           int
	Failed          int
	SkippedDryRun   int
	BytesUploaded   int64
	ModTimeDisabled bool
	GlobalErr       error
}

// ExitCode returns 0 on clean completion, 1 if any per-file failures occurred,
// or 2 if stopped on a global error.
func (s Summary) ExitCode() int {
	if s.GlobalErr != nil {
		return classify.ExitGlobalError
	}
	if s.Failed > 0 {
		return classify.ExitPerFileFailures
	}
	return classify.ExitOK
}

// Run executes the resumable migration loop against client using db.
func Run(ctx context.Context, db *manifest.DB, client *quark.Client, opts Options) (Summary, error) {
	if opts.Jobs <= 0 {
		opts.Jobs = defaultJobs
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Backoff == nil {
		opts.Backoff = classify.NewBackoff()
	}

	var sum Summary

	// Resolve and persist zip timezone.
	zipTZ := opts.ZipTZ
	if zipTZ == "" {
		savedTZ, err := db.GetMeta(ctx, "zip_tz")
		if err != nil {
			return sum, err
		}
		if savedTZ != "" {
			zipTZ = savedTZ
		} else {
			zipTZ = defaultZipTZName
		}
	}
	loc, err := time.LoadLocation(zipTZ)
	if err != nil {
		return sum, fmt.Errorf("invalid --zip-tz %q: %w", zipTZ, err)
	}

	// Resolve target drive from DeviceStatus and manifest meta.
	dev, err := selectDevice(ctx, db, client, opts.Serial)
	if err != nil {
		sum.GlobalErr = err
		return sum, err
	}

	driveTo := opts.DriveTo
	if driveTo == "" {
		savedDriveTo, err := db.GetMeta(ctx, "drive_to")
		if err != nil {
			return sum, err
		}
		if savedDriveTo != "" {
			driveTo = savedDriveTo
		} else {
			driveTo = layout.DefaultDriveTo
		}
	}

	if !opts.DryRun {
		_ = db.SetMeta(ctx, "host", client.Host)
		_ = db.SetMeta(ctx, "serial", dev.Serial)
		_ = db.SetMeta(ctx, "drive_to", driveTo)
		_ = db.SetMeta(ctx, "zip_tz", zipTZ)
	}

	// Compute remaining bytes and check free space before starting.
	stats, err := db.StateStats(ctx)
	if err != nil {
		return sum, err
	}
	remainingBytes := stats[manifest.StatePending].Bytes + stats[manifest.StateSending].Bytes
	remainingCount := stats[manifest.StatePending].Count + stats[manifest.StateSending].Count

	if !opts.SkipFreeSpec && dev.AvailableBytes > 0 && remainingBytes+freeSpaceMargin > dev.AvailableBytes {
		fullErr := &classify.DriveFullError{
			AvailableBytes: dev.AvailableBytes,
			NeededBytes:    remainingBytes + freeSpaceMargin,
		}
		sum.GlobalErr = fullErr
		return sum, fullErr
	}

	if opts.DryRun {
		_, _ = fmt.Fprintf(opts.Stdout, "Dry run: %d files (%d bytes) pending -> drive %q (%s, %d bytes available), destination %s\n",
			remainingCount, remainingBytes, dev.Serial, dev.Filesystem, dev.AvailableBytes, driveTo)
		pending, err := db.EntriesByState(ctx, manifest.StatePending)
		if err != nil {
			return sum, err
		}
		for _, e := range pending {
			m, err := layout.MapPath(e.Name, layout.Options{DriveTo: driveTo, Filesystem: dev.Filesystem})
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(opts.Stdout, "  %s -> %s (%d bytes)\n", e.Name, m.DestPath, e.Size)
			sum.SkippedDryRun++
		}
		return sum, nil
	}

	// Recover any entries left in `sending` by a prior crash.
	sending, err := db.SendingEntries(ctx)
	if err != nil {
		return sum, err
	}
	for _, e := range sending {
		if err := recoverSendingEntry(ctx, db, client, e, dev.Serial, driveTo, dev.Filesystem); err != nil {
			res := classify.Classify(err)
			if res.Kind == classify.KindGlobalStop {
				sum.GlobalErr = err
				return sum, err
			}
			// Revert to pending so the main loop retries cleanly.
			_ = db.Transition(ctx, e.ID, manifest.StatePending, manifest.TransitionUpdate{})
		}
	}

	// Process pending entries one part at a time in part order so each zip is read sequentially.
	parts, err := db.ListParts(ctx)
	if err != nil {
		return sum, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var (
		mu              sync.Mutex
		globalErr       error
		modTimeDisabled atomic.Bool
		modTimeWarned   atomic.Bool
		landedCount     atomic.Int64
		datedCount      atomic.Int64
		failedCount     atomic.Int64
		bytesUploaded   atomic.Int64
	)

	setGlobalErr := func(err error) {
		mu.Lock()
		if globalErr == nil {
			globalErr = err
			cancelRun()
		}
		mu.Unlock()
	}

	trySetModTime := func(c context.Context, entry manifest.Entry, landedPath string) {
		if modTimeDisabled.Load() {
			return
		}
		mt := reinterpretZipTime(entry.ZipTime, loc)
		err := client.SetModTime(c, landedPath, dev.Serial, mt)
		if errors.Is(err, quark.ErrUnsupported) {
			modTimeDisabled.Store(true)
			if modTimeWarned.CompareAndSwap(false, true) {
				_, _ = fmt.Fprintln(opts.Stderr, "warning: Quark does not support setting modification times yet; skipping mtimes for this run")
			}
			return
		}
		if err != nil {
			// Non-fatal: leave entry in landed state so a later run sweeps it.
			return
		}
		if err := db.Transition(c, entry.ID, manifest.StateDated, manifest.TransitionUpdate{}); err == nil {
			datedCount.Add(1)
		}
	}

	for _, part := range parts {
		if runCtx.Err() != nil {
			break
		}
		partEntries, err := db.EntriesByPart(runCtx, part.ID)
		if err != nil {
			setGlobalErr(err)
			break
		}
		var pending []manifest.Entry
		for _, e := range partEntries {
			if e.State == manifest.StatePending {
				pending = append(pending, e)
			}
		}
		if len(pending) == 0 {
			continue
		}

		zr, err := zip.OpenReader(part.Path)
		if err != nil {
			setGlobalErr(fmt.Errorf("open part %q: %w", part.Path, err))
			break
		}
		byName := make(map[string]*zip.File, len(zr.File))
		for _, zf := range zr.File {
			byName[zf.Name] = zf
		}

		jobsCh := make(chan manifest.Entry)
		var wg sync.WaitGroup
		for i := 0; i < opts.Jobs; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for entry := range jobsCh {
					if runCtx.Err() != nil {
						return
					}
					zf, ok := byName[entry.Name]
					if !ok {
						_ = db.Transition(ctx, entry.ID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true})
						_ = db.Transition(ctx, entry.ID, manifest.StateFailed, manifest.TransitionUpdate{LastError: "entry missing from zip part"})
						failedCount.Add(1)
						continue
					}

					m, err := layout.MapPath(entry.Name, layout.Options{DriveTo: driveTo, Filesystem: dev.Filesystem})
					if err != nil {
						_ = db.Transition(ctx, entry.ID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true})
						_ = db.Transition(ctx, entry.ID, manifest.StateFailed, manifest.TransitionUpdate{LastError: err.Error()})
						failedCount.Add(1)
						continue
					}

					landedPath, uploadedBytes, perFileErr, gErr := uploadOneWithRetry(
						runCtx, db, client, entry, zf, m, dev.Serial, opts.APIPrefix, opts.Backoff, &mu,
					)
					if gErr != nil {
						// Revert sending -> pending so next run picks it up cleanly.
						_ = db.Transition(context.Background(), entry.ID, manifest.StatePending, manifest.TransitionUpdate{})
						setGlobalErr(gErr)
						return
					}
					if perFileErr != nil {
						_ = db.Transition(context.Background(), entry.ID, manifest.StateFailed, manifest.TransitionUpdate{LastError: perFileErr.Error()})
						failedCount.Add(1)
						continue
					}
					landedCount.Add(1)
					bytesUploaded.Add(uploadedBytes)
					trySetModTime(runCtx, entry, landedPath)
				}
			}()
		}

	feedLoop:
		for _, e := range pending {
			select {
			case <-runCtx.Done():
				break feedLoop
			case jobsCh <- e:
			}
		}
		close(jobsCh)
		wg.Wait()
		_ = zr.Close()
	}

	// Backfill modification times for any previously landed entries when supported.
	if globalErr == nil && runCtx.Err() == nil && !modTimeDisabled.Load() {
		landed, err := db.EntriesByState(runCtx, manifest.StateLanded)
		if err == nil {
			for _, e := range landed {
				if runCtx.Err() != nil || modTimeDisabled.Load() {
					break
				}
				lp := e.LandedPath
				if lp == "" {
					lp = e.DestPath
				}
				if lp != "" {
					trySetModTime(runCtx, e, lp)
				}
			}
		}
	}

	if globalErr == nil && ctx.Err() != nil {
		globalErr = ctx.Err()
	}

	sum.Landed = int(landedCount.Load())
	sum.Dated = int(datedCount.Load())
	sum.Failed = int(failedCount.Load())
	sum.BytesUploaded = bytesUploaded.Load()
	sum.ModTimeDisabled = modTimeDisabled.Load()
	sum.GlobalErr = globalErr
	return sum, globalErr
}

func uploadOneWithRetry(
	ctx context.Context,
	db *manifest.DB,
	client *quark.Client,
	entry manifest.Entry,
	zf *zip.File,
	m layout.Mapping,
	serial, apiPrefix string,
	backoff *classify.Backoff,
	backoffMu *sync.Mutex,
) (landedPath string, bytesSent int64, perFileErr error, globalErr error) {
	if err := db.Transition(ctx, entry.ID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true}); err != nil {
		return "", 0, nil, err
	}

	keepBoth := false
	for {
		if ctx.Err() != nil {
			return "", 0, nil, ctx.Err()
		}

		res, err := upload.ZipEntry(ctx, client, zf, upload.Options{
			RootDir:   m.RootDir,
			FileName:  m.FileName,
			Serial:    serial,
			KeepBoth:  keepBoth,
			APIPrefix: apiPrefix,
		})
		if err == nil {
			backoffMu.Lock()
			backoff.Reset()
			backoffMu.Unlock()
			if tErr := db.Transition(context.Background(), entry.ID, manifest.StateLanded, manifest.TransitionUpdate{
				LandedPath: res.LandedPath,
			}); tErr != nil {
				return "", 0, nil, tErr
			}
			return res.LandedPath, res.BytesSent, nil, nil
		}

		// If the run context was canceled or timed out while this upload was in flight,
		// always treat the error as a global stop so the entry reverts to pending.
		if ctx.Err() != nil {
			return "", 0, nil, ctx.Err()
		}

		// Resolve HTTP 409 conflict by checking existing file size + streaming CRC-32 readback.
		if errors.Is(err, upload.ErrConflict) && !keepBoth {
			match, checkErr := remoteMatchesCRC(ctx, client, m.DestPath, serial, entry.Size, entry.CRC32)
			if checkErr != nil {
				cls := classify.Classify(checkErr)
				if cls.Kind == classify.KindGlobalStop {
					return "", 0, nil, checkErr
				}
			} else if match {
				if tErr := db.Transition(context.Background(), entry.ID, manifest.StateLanded, manifest.TransitionUpdate{
					LandedPath: m.DestPath,
				}); tErr != nil {
					return "", 0, nil, tErr
				}
				return m.DestPath, 0, nil, nil
			}
			keepBoth = true
			continue
		}

		cls := classify.Classify(err)
		switch cls.Kind {
		case classify.KindPerFile:
			return "", 0, err, nil
		case classify.KindGlobalStop:
			return "", 0, nil, err
		case classify.KindGlobalTransient:
			backoffMu.Lock()
			delay, ok := backoff.Next()
			backoffMu.Unlock()
			if !ok {
				return "", 0, nil, fmt.Errorf("transient outage exceeded retry window: %w", err)
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", 0, nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func recoverSendingEntry(
	ctx context.Context,
	db *manifest.DB,
	client *quark.Client,
	entry manifest.Entry,
	serial, driveTo, fs string,
) error {
	dest := entry.DestPath
	if dest == "" {
		m, err := layout.MapPath(entry.Name, layout.Options{DriveTo: driveTo, Filesystem: fs})
		if err != nil {
			return db.Transition(ctx, entry.ID, manifest.StatePending, manifest.TransitionUpdate{})
		}
		dest = m.DestPath
	}
	match, err := remoteMatchesCRC(ctx, client, dest, serial, entry.Size, entry.CRC32)
	if err != nil {
		if errors.Is(err, quark.ErrNotFound) {
			return db.Transition(ctx, entry.ID, manifest.StatePending, manifest.TransitionUpdate{})
		}
		return err
	}
	if match {
		return db.Transition(ctx, entry.ID, manifest.StateLanded, manifest.TransitionUpdate{LandedPath: dest})
	}
	return db.Transition(ctx, entry.ID, manifest.StatePending, manifest.TransitionUpdate{})
}

// remoteMatchesCRC checks whether filePath on Quark has exact size and exact CRC-32.
// Equal size alone never counts as a match.
func remoteMatchesCRC(ctx context.Context, client *quark.Client, filePath, serial string, wantSize int64, wantCRC uint32) (bool, error) {
	st, err := client.StatFile(ctx, filePath, serial)
	if err != nil {
		return false, err
	}
	if st.IsDir || st.Size != wantSize {
		return false, nil
	}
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

func selectDevice(ctx context.Context, db *manifest.DB, client *quark.Client, requestedSerial string) (quark.Device, error) {
	devices, err := client.DeviceStatus(ctx)
	if err != nil {
		return quark.Device{}, err
	}

	savedSerial, err := db.GetMeta(ctx, "serial")
	if err != nil {
		return quark.Device{}, err
	}

	target := requestedSerial
	if target == "" {
		target = savedSerial
	}
	if target != "" {
		for _, d := range devices {
			if d.Serial == target {
				return d, nil
			}
		}
		return quark.Device{}, fmt.Errorf("%w: serial %q", classify.ErrDeviceNotFound, target)
	}

	if len(devices) == 1 {
		return devices[0], nil
	}
	if len(devices) == 0 {
		return quark.Device{}, classify.ErrDeviceNotFound
	}
	return quark.Device{}, fmt.Errorf("multiple storage devices found; specify --serial explicitly")
}

// reinterpretZipTime treats the wall-clock fields of DOS zipTime as belonging to loc.
func reinterpretZipTime(zipTime time.Time, loc *time.Location) time.Time {
	u := zipTime.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(), u.Second(), 0, loc).UTC()
}
