package status

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/autobutler-org/quark-migrator/internal/manifest"
)

func TestStatusTextAndJSONGolden(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	stateDir := t.TempDir()
	db, err := manifest.Open(ctx, filepath.Join(stateDir, "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.SetMeta(ctx, "host", "https://quark.local"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, "serial", "USB-001"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, "drive_to", "/Google Drive"); err != nil {
		t.Fatal(err)
	}

	p1, _, err := db.AddPart(ctx, manifest.Part{
		Path: "takeout-20261104T000000Z-1-001.zip", GroupNum: 1, PartIndex: 1, Size: 1000, CentralDirSHA256: "sha1",
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, _, err := db.AddPart(ctx, manifest.Part{
		Path: "takeout-20261104T000000Z-1-003.zip", GroupNum: 1, PartIndex: 3, Size: 2000, CentralDirSHA256: "sha3",
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = db.AddEntry(ctx, manifest.Entry{
		PartID: p1, Name: "Takeout/Drive/pending.txt", Size: 100, CRC32: 1, ZipTime: time.Unix(1700000000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	landedID, _, err := db.AddEntry(ctx, manifest.Entry{
		PartID: p1, Name: "Takeout/Drive/done.txt", Size: 250, CRC32: 2, ZipTime: time.Unix(1700000000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, landedID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, landedID, manifest.StateLanded, manifest.TransitionUpdate{LandedPath: "/Google Drive/done.txt"}); err != nil {
		t.Fatal(err)
	}
	failID, _, err := db.AddEntry(ctx, manifest.Entry{
		PartID: p3, Name: "Takeout/Drive/corrupt.zip", Size: 50, CRC32: 3, ZipTime: time.Unix(1700000000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, failID, manifest.StateSending, manifest.TransitionUpdate{IncAttempt: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, failID, manifest.StateFailed, manifest.TransitionUpdate{LastError: "zip: checksum error"}); err != nil {
		t.Fatal(err)
	}

	rep, err := Build(ctx, db, stateDir)
	if err != nil {
		t.Fatal(err)
	}

	var textBuf bytes.Buffer
	WriteText(&textBuf, rep)
	wantText := "Target host:  https://quark.local\n" +
		"Drive serial: USB-001\n" +
		"Drive folder: /Google Drive\n" +
		"Parts added:  2\n" +
		"  group 1: 2 parts (missing: [2])\n" +
		"Entries (3 files, 400 bytes):\n" +
		"  pending:  1 files (100 bytes)\n" +
		"  sending:  0 files (0 bytes)\n" +
		"  landed:   1 files (250 bytes)\n" +
		"  dated:    0 files (0 bytes)\n" +
		"  verified: 0 files (0 bytes)\n" +
		"  failed:   1 files (50 bytes)\n" +
		"Recent failures (last 1):\n" +
		"  Takeout/Drive/corrupt.zip (attempts=1): zip: checksum error\n" +
		"Full report:  " + filepath.Join(stateDir, "report.txt") + "\n"
	if textBuf.String() != wantText {
		t.Fatalf("text output mismatch:\ngot:\n%s\nwant:\n%s", textBuf.String(), wantText)
	}

	var jsonBuf bytes.Buffer
	if err := WriteJSON(&jsonBuf, rep); err != nil {
		t.Fatal(err)
	}
	var decoded Report
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, jsonBuf.String())
	}
	if decoded.TargetHost != "https://quark.local" || decoded.DriveSerial != "USB-001" || decoded.TotalFiles != 3 || decoded.TotalBytes != 400 {
		t.Fatalf("decoded JSON mismatch: %+v", decoded)
	}
	if len(decoded.Groups) != 1 || len(decoded.Groups[0].MissingParts) != 1 || decoded.Groups[0].MissingParts[0] != 2 {
		t.Fatalf("decoded JSON groups mismatch: %+v", decoded.Groups)
	}
	if len(decoded.RecentFailures) != 1 || decoded.RecentFailures[0].LastError != "zip: checksum error" {
		t.Fatalf("decoded JSON failures mismatch: %+v", decoded.RecentFailures)
	}
}
