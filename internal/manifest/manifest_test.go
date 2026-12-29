package manifest

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestStateTransitionsTable(t *testing.T) {
	t.Parallel()

	allowed := map[[2]State]bool{
		{StatePending, StateSending}:  true,
		{StateSending, StateLanded}:   true,
		{StateSending, StatePending}:  true,
		{StateSending, StateFailed}:   true,
		{StateLanded, StateDated}:     true,
		{StateLanded, StateVerified}:  true,
		{StateLanded, StateFailed}:    true,
		{StateDated, StateVerified}:   true,
		{StateDated, StateFailed}:     true,
		{StateFailed, StatePending}:   true,
	}

	ctx := context.Background()
	for _, from := range AllStates {
		for _, to := range AllStates {
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				t.Parallel()
				want := allowed[[2]State{from, to}]
				if got := CanTransition(from, to); got != want {
					t.Fatalf("CanTransition(%s, %s) = %v, want %v", from, to, got, want)
				}

				db, err := Open(ctx, filepath.Join(t.TempDir(), "manifest.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()

				partID, _, err := db.AddPart(ctx, Part{
					Path:             "takeout-20260101T000000Z-1-001.zip",
					GroupNum:         1,
					PartIndex:        1,
					Size:             100,
					CentralDirSHA256: "abc",
				})
				if err != nil {
					t.Fatal(err)
				}
				entryID, _, err := db.AddEntry(ctx, Entry{
					PartID:  partID,
					Name:    "Takeout/Drive/a.txt",
					Size:    10,
					CRC32:   0xdeadbeef,
					ZipTime: time.Unix(1700000000, 0).UTC(),
					State:   from,
				})
				if err != nil {
					t.Fatal(err)
				}

				err = db.Transition(ctx, entryID, to, TransitionUpdate{
					IncAttempt: to == StateSending,
					LandedPath: "/Google Drive/a.txt",
				})
				if want && err != nil {
					t.Fatalf("Transition(%s -> %s) unexpectedly failed: %v", from, to, err)
				}
				if !want && !errors.Is(err, ErrIllegalTransition) {
					t.Fatalf("Transition(%s -> %s) err = %v, want ErrIllegalTransition", from, to, err)
				}
			})
		}
	}
}

func TestDuplicateIdentityAcrossTwoParts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	p1, created1, err := db.AddPart(ctx, Part{
		Path:             "takeout-20260101T000000Z-1-001.zip",
		GroupNum:         1,
		PartIndex:        1,
		Size:             1024,
		CentralDirSHA256: "sha-part-1",
	})
	if err != nil || !created1 {
		t.Fatalf("AddPart 1: created=%v err=%v", created1, err)
	}
	p2, created2, err := db.AddPart(ctx, Part{
		Path:             "takeout-20260201T000000Z-1-001.zip",
		GroupNum:         1,
		PartIndex:        1,
		Size:             1024,
		CentralDirSHA256: "sha-part-2",
	})
	if err != nil || !created2 {
		t.Fatalf("AddPart 2: created=%v err=%v", created2, err)
	}

	e1, new1, err := db.AddEntry(ctx, Entry{
		PartID: p1, Name: "Takeout/Drive/Report.pdf", Size: 4096, CRC32: 0x12345678,
	})
	if err != nil || !new1 {
		t.Fatalf("AddEntry 1: new=%v err=%v", new1, err)
	}
	e2, new2, err := db.AddEntry(ctx, Entry{
		PartID: p2, Name: "Takeout/Drive/Report.pdf", Size: 4096, CRC32: 0x12345678,
	})
	if err != nil || new2 {
		t.Fatalf("AddEntry 2: new=%v err=%v", new2, err)
	}
	if e1 != e2 {
		t.Fatalf("expected duplicate identity to return same entry ID: %d != %d", e1, e2)
	}

	sources, err := db.EntrySources(ctx, e1)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 || sources[0] != p1 || sources[1] != p2 {
		t.Fatalf("sources = %v, want [%d %d]", sources, p1, p2)
	}

	counts, err := db.StateCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StatePending] != 1 {
		t.Fatalf("pending count = %d, want 1", counts[StatePending])
	}
}

func TestUncommittedWriteConsistentOnReopen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "manifest.db")

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	p1, _, err := db.AddPart(ctx, Part{
		Path: "takeout-20260101T000000Z-1-001.zip", GroupNum: 1, PartIndex: 1, Size: 500, CentralDirSHA256: "sha1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.AddEntry(ctx, Entry{PartID: p1, Name: "Takeout/Drive/committed.txt", Size: 1, CRC32: 1}); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash mid-transaction: open a tx, insert an entry, and close DB without committing.
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := addEntryTx(ctx, tx, Entry{PartID: p1, Name: "Takeout/Drive/uncommitted.txt", Size: 2, CRC32: 2}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Reopen and confirm only the committed entry is present and database is healthy.
	db2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen after uncommitted write failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	pending, err := db2.NextPending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Name != "Takeout/Drive/committed.txt" {
		t.Fatalf("unexpected pending entries after reopen: %+v", pending)
	}
}

func TestParsePartFilename(t *testing.T) {
	t.Parallel()

	g, idx, ok := ParsePartFilename("/tmp/downloads/takeout-20261104T120000Z-5-003.zip")
	if !ok || g != 5 || idx != 3 {
		t.Fatalf("got (%d, %d, %v), want (5, 3, true)", g, idx, ok)
	}
	if _, _, ok := ParsePartFilename("random.zip"); ok {
		t.Fatal("expected random.zip not to match Takeout part pattern")
	}
}
