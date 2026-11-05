# ADR 0001: Moving a Google Takeout export into a Quark

- Status: proposed
- Date: 2026-11-04

## Context

A Quark is a self-hosted personal cloud (Go backend, Flutter client) running on a small device at home, often
with a USB drive attached. Its owner is leaving Google with a Takeout export of about 950 GB, delivered as
~2 GB parts named `takeout-<timestamp>-<n>-NNN.zip`, so roughly 475 parts. Uploading them through the Quark app
onto a USB SSD attached to the Quark was very slow.

What the owner wants:

1. **A CLI** that does the move without supervision and survives being stopped and restarted.
2. **The same folder structure they had in Google Drive.**
3. **Extracted files, not zips.** Nothing ends up hidden inside an archive in Quark.
4. **Nothing Google-specific in Quark.** All Takeout knowledge lives in this repository. Quark gets only
   generic features that any client would want.

Constraints the owner did not state but the design has to live with:

- **The export will not be on one disk at once.** 950 GB of parts is more than a typical laptop has free, and
  Takeout download links expire (Google says after about a week). The owner downloads a batch, moves it, deletes
  it, and downloads the next. The tool has to work on whatever parts are present, in any order.
- **The run spans days and interruptions.** Laptop sleep, Wi-Fi drops, a Quark self-update restart, the drive
  being unplugged, the drive filling up, and a session token expiring all have to stop or pause the run
  without losing or corrupting anything.
- **The owner needs proof, not a progress bar.** At the end they must be able to see that every file in every
  part is in Quark, intact, before they delete the parts or close the Google account.

### What the sample shows

The first 10 parts (21.5 GB, 3,820 files) were read with `zipinfo` and a central-directory parser. Nothing
was extracted.

- **Only `Takeout/Drive/` is present.** No Photos, Mail, or other products in these 10 parts. There is no
  `archive_browser.html` either; it may be in a later part.
- **Folders are scattered across parts, not split at one point.** 276 of 300 folders have files in more than one
  part, and 118 have files in all 10. Each part touches about 200 of the 300 folders. A folder is complete only
  after the last part is processed.
- **No directory entries.** Every entry is a file, so empty Drive folders are not in the export and folders
  have no modification time.
- **File times are DOS timestamps only**: 2-second resolution, no time zone, and no extended-timestamp field.
  All 3,820 fall within five days in March 2023, which looks like when the files were put into Drive, not when
  they were made.
- **Names are clean UTF-8.** Every entry sets the UTF-8 flag (general-purpose flags `0x808`) and carries an
  Info-ZIP Unicode Path field identical to the raw name. Go's `archive/zip` reads them correctly. There are
  14 non-ASCII paths, no case-insensitive collisions within a folder, and no characters exFAT or NTFS
  forbid. The longest path is 198 bytes, and the longest name 60 bytes.
- **Every entry is deflated with a data descriptor**, so sizes and CRC-32 values come from the central directory, not
  the local headers. Files are 4 MB median and 110 MB at most, with no zero-byte files.
- **About a quarter of the bytes are duplicates.** 757 files are named `X(1).ext` next to a byte-identical
  `X.ext` (same CRC-32 and size), and 883 groups of identical files hold 5.3 GB of the 21.5 GB. These are what was
  in Drive. The `X(1).ext` form (no space) is most likely how Takeout exports two same-named files in one
  folder, which Drive allows.

### What Takeout is reported to do but the sample cannot confirm

Photos sidecars (`*.supplemental-metadata.json`, truncated names, moved `(1)` counters, `-edited` copies),
album folders that duplicate `Photos from YYYY/` entries, Docs/Sheets/Slides converted to Office formats,
shared-with-me items left out, product folder names translated into the account's language, and how a single
file larger than the part size is packaged. None of it appears in the sample. The design does not depend on
any of it until a part that shows it is in hand.

### What Quark offers (quark `main` at 13b2b961)

- **Multipart upload** (`POST /api/v0/files/upload[/{rootDir}]`, `?serial=` for a USB drive) streams each part
  through `VFS.Write` into a temp file beside the destination and renames it into place
  (`pkg/util/uploadutil/destination.go:40-95`, `pkg/util/storageutil/durable.go:48`). It never stages on
  internal storage, so the slow USB path in quark#3970 does not apply to it. It creates `rootDir` if missing,
  has no body size limit, and a body cut off mid-file leaves nothing behind (`destination.go:85-89`). A taken
  name is `409` unless `overwrite` or `keepBoth`.
- **Chunked upload sessions** (`/api/v0/files/upload-session`) are what the app uses for large files. They are
  in memory only (`uploadutil.go:257`), capped at 32 per user (`uploadutil.go:38`), idle out after 24 hours,
  and are staged on internal storage. That staging is quark#3970 and the slowness the owner saw.
- **No client-set modification time.** A landed file's mtime is the upload time. No issue covers this.
- **Photo dates already fall back to mtime.** Sorting by taken time uses EXIF when present and the file's
  mtime otherwise (`pkg/util/photoutil/list.go:232-239`). That is why every undated upload groups under the
  upload month (quark#3356). Setting mtime is therefore enough to date a photo.
- **Server-side extract** (`POST /api/v0/files/extract`) unpacks into a new folder beside the archive, named
  after it and numbered if taken (`pkg/util/fileutil/archive.go:487-505`). Limits: 100,000 entries,
  10 GiB per entry, 256 GiB total (`archive.go:64-69`).
- **Files written to disk behind Quark's back are adopted, eventually.** The file index walks every device at
  startup and walks a device when it appears (`pkg/util/indexutil/index.go:293-295`), and the content and photo
  backfills run at startup (`internal/server/content_indexer.go:207`, `internal/server/photo_hashes.go:18`). An
  admin needs no ownership rows (`pkg/util/accessutil/accessutil.go:359`). A USB drive's files live under
  `<mount>/quark/data/files` (`pkg/util/storageutil/dir.go:95`), but that layout is private to Quark.
- **Device status** (`GET /api/v0/storage/devices/status`) reports each drive's serial, filesystem and
  available bytes.
- **Albums** (`/api/v0/albums`) hold pointers (device serial and path) to files, not copies.
- **Auth**: login takes a key derived from the password, `Argon2id(password, salt, t=3, m=64 MiB, p=1)` then
  `HKDF-SHA256(info "auth")`, salt from `GET /auth/salt` (`pkg/util/authutil/authutil.go:414-429`). The session
  token renews on use for 30 days, up to 90 days in total (`pkg/util/authutil/service.go:25,32`).
- **No content hash** is exposed by stat or listing. The only way to check a landed file's bytes is to read it
  back.

## Decision

### 1. A standalone Go CLI over Quark's public HTTP API

`quark-migrator` is one static Go binary in its own module. It does not import `github.com/autobutler-org/quark`.
It copies the ~20-line key derivation, pinned with a test against Quark's vectors. It builds for macOS, Linux
and Windows on amd64 and arm64, so it can also run on the Quark device itself (section 9). It reads each entry
with `archive/zip`, which reads an entry at an offset without extracting the part and checks its CRC-32 at end of stream.

### 2. Stream each entry into its own multipart upload

Each zip entry is opened, streamed through an `io.Pipe` into a one-file multipart `POST`, and never written to
local disk or held in memory. When `archive/zip` reports a CRC mismatch at the end of an entry, the pipe is
closed with that error, so the request body breaks mid-part and Quark discards the temp file. A corrupt entry can
never land as a complete-looking file. A test pins this behavior.

Multipart rather than sessions is the default for every file. It writes straight onto the USB drive with no
staging, holds no server-side state that a restart drops, and does not count against the 32-session cap. The
cost is that a dropped connection restarts that one file. In the sample that is at most 110 MB. Sessions are
reconsidered only if real exports carry multi-gigabyte files over a link that drops often, and only after
quark#3970.

### 3. Batches, in any order, with no global plan

A Drive entry's destination is a pure function of its path, so nothing has to be known about other parts
before it is uploaded. Folders scattered over many parts merge on their own, because each upload creates its
`rootDir`. The tool therefore processes whatever parts it has been given, and the owner works in batches:

```text
download a batch → add → run → verify → delete the parts verify lists as safe → next batch
```

The one global question, whether every part has been seen, is answered at the end (section 8).

### 4. Destination layout

| Takeout source      | Lands at                                                       |
| ------------------- | -------------------------------------------------------------- |
| `Takeout/Drive/**`  | `--drive-to` (default `/Google Drive`), same tree, same names |
| any other product   | `/Google Takeout/<product folder>/**`, extracted as-is        |

- `--serial` picks the USB drive. Without it the tool lists the drives from device status and asks.
- Names are used byte-for-byte. The only exception is a name the target filesystem cannot hold (device status
  gives the filesystem): exFAT and NTFS forbid `"*:<>?\|`, control characters, and trailing dots or spaces, and
  fold case. Such a name gets a deterministic replacement, and every replacement is listed in the report. The
  sample has none.
- Nothing is deduplicated, Drive's numbered duplicates included. Dropping them would change the owner's
  folders, so the report states the duplicate count and bytes instead.
- Anything that is not recognized as Drive, including a product folder whose name is in another language, lands
  as-is. The safe failure is "extracted under its own name", never "skipped".
- Google Photos is extracted as-is in v1, sidecars included, so nothing is lost. The cleanup is deferred (see
  "Google Photos").
- The tool only adds files. It never overwrites, deletes or moves anything in Quark.

### 5. Modification times: one generic Quark feature

File bytes are never rewritten. Each entry's zip time is recorded in the manifest and applied through a new
generic Quark feature, **set a file's modification time**: an authenticated call naming a file (path and
serial) and a time, applied with `Chtimes` through the file's namespace and published as a file event so the
file index picks it up. No existing issue covers it, so it needs a new one. It is a separate call, not an
upload field, so that the same call can date a file long after it landed: files uploaded before the feature
ships, and Photos once their sidecars are read (see "Google Photos"). Any sync client wants it (rsync `-t`,
WebDAV `PROPPATCH`, the app's own uploads).

Until Quark has it, files land with upload-time mtimes, and `run` applies the recorded times to every landed
file once the call answers. Because the zip times have no time zone, the tool takes them as UTC unless
`--zip-tz` says otherwise (see "Open questions").

### 6. State and idempotency

A local SQLite manifest (pure-Go driver) per migration:

- `parts(path, index, size, central_dir_sha256, added_at)`
- `entries(part, name, size, crc32, zip_time, dest_path, state, attempts, last_error)`, with `state` one of
  `pending → sending → landed → dated → verified`

An entry's identity is `(Takeout path, size, crc32)`, all from the central directory. A part re-downloaded under a new
name, or a later export, yields the same identities, and they are skipped.

- An entry is marked `sending` before its request and `landed` after Quark answers with its path.
- A `409` on an entry the manifest has not seen land (a crash between commit and record, a lost manifest, a
  case-fold collision on exFAT) is resolved by reading the existing file back and comparing CRC-32 and size.
  If they match, the entry is landed. If they differ, the entry lands under Quark's numbered name (`keepBoth`)
  and the report lists it. Equal size alone never counts as a match.
- **A second export later** is one-way and additive. An unchanged file is skipped. A changed file at the same path
  lands beside the old one, and the report lists it. A file deleted from Drive stays in Quark.

### 7. Failure handling

Errors fall into two kinds. A per-file error fails that entry and the run moves on. A global error stops
every worker, keeps every entry's state where it was, and the run exits or waits with a plain message.

| What happens                                   | How it shows                              | What the tool does                                    |
| ---------------------------------------------- | ----------------------------------------- | ----------------------------------------------------- |
| Laptop sleeps, Wi-Fi drops, Quark restarts     | connection error, `502/503`                | global: back off and retry the same entries for 10 min, then exit |
| Token expired or revoked                       | `401`                                     | global: exit, "run `login` again"                     |
| Drive unplugged                                | `404` device not found, or the serial gone from device status | global: exit, "plug the drive back in"  |
| Drive full                                     | free space below the batch's remaining bytes before or during the run, or a `5xx` while space is low | global: exit with the bytes needed |
| A part is truncated or unreadable              | `archive/zip` cannot open it               | the part is refused at `add`                          |
| An entry fails its CRC                          | `zip.ErrChecksum`                         | per-file: aborted mid-body, reported, never retried   |
| A name Quark refuses                           | `400`                                     | per-file: reported with the name                      |

Free space is checked against device status before each batch, and again whenever a `5xx` arrives. A
`sending` entry found at startup is treated like an unexplained `409` (read back, compare). The tool cannot
keep a laptop awake. The docs say to run it under `systemd-inhibit` or `caffeinate`. An interrupted run picks up
where it stopped.

### 8. Verification

`verify` answers "did everything make it?" in terms the owner can act on:

1. **Every entry landed.** It counts entries per state and lists every failure and every rename.
2. **Quark still holds them.** It walks the destination folders through the listing API and checks that every
   landed entry is there at its recorded path with its recorded size. It finds files that were moved or
   deleted since they landed.
3. **The bytes are intact** (`--deep`). It reads every file back and compares CRC-32 with the zip header.
   This needs only the manifest, not the parts, so it can run after the parts are deleted. Over 950 GB it
   costs about as long as the upload, so it is opt-in. It can run in the background.
4. **The export is complete.** `--parts N`, the count Takeout's download page shows, checks that parts 001..N
   have all been added and that none is missing in between. Without it, `verify` can only report gaps in the
   numbering.
5. **Safe to delete.** It lists the parts whose every entry has passed checks 1 and 2 (or 3 with `--deep`).

The output is a short summary (files, bytes, renamed, duplicate, failed, parts missing), plus a full report
file listing each problem by path.

### 9. Throughput and where to run it

- `--jobs N` (default 4) files in flight, fed from one part at a time so each part is read sequentially. Memory is
  `jobs × copy buffer`.
- Use the Quark's LAN address, not a relayed tailnet path.
- The same binary runs on the Quark device (linux/arm64) against `https://localhost`, reading parts from a
  second USB drive. That takes Wi-Fi out of the path and needs no new code. It is the fallback if a
  laptop-to-Quark run is too slow.
- No Quark issue is a prerequisite. quark#3970 matters only for sessions, and quark#3971/#3972 only for watching
  uploads from the app.

### 10. Commands

```text
quark-migrator login   --host https://quark.local [-u name]
quark-migrator add     PART.zip...           # read central directories, record entries, print what is in them
quark-migrator run     [--serial S] [--drive-to PATH] [--jobs 4] [--dry-run]
quark-migrator status
quark-migrator verify  [--deep] [--parts N]
```

`add` prints products, file and byte counts, duplicates, names that need replacing, and parts missing from the
numbering. `run --dry-run` prints destinations and the free-space check without uploading. The tool never deletes
a part. `verify` says which parts are safe to delete.

### 11. Credentials

`login` prompts for the password, derives the key, logs in, and keeps only the session token, in a 0600 file
under the user's config directory. The device's self-signed certificate is pinned on first use: `login` shows
its SHA-256 fingerprint, asks the owner to confirm, and stores it. A changed certificate is a hard error.

## Google Photos (deferred)

Not designed until a part with `Google Photos/` is in hand, because the sample has none and the owner did not
ask for it. Until then v1 extracts it as-is, which is lossless. The intended follow-up, a `photos` command,
works on what is already in Quark rather than on the parts, which avoids the sidecar-in-another-part problem
entirely:

- read each sidecar back from Quark (small and bounded), match it to its media file, and date the file with
  the set-modification-time call;
- for album folders, create a Quark album pointing at the matching `Photos from YYYY` copy (same size and
  CRC-32 from the manifest), then move the album-folder duplicate to Quark's trash;
- move sidecars out of the way and report every media file left unmatched.

Every step uses generic Quark APIs. Whether album folders should stay as folders, given the owner thinks in
folders, is an open question.

## Consequences

- Quark needs one new generic feature, setting a file's modification time, and the migration works without it
  (with upload-time dates) until it ships.
- The owner can start with the parts already downloaded and delete parts as they are verified.
- Drive's tree, names and duplicates arrive unchanged. Empty Drive folders do not, because Takeout does not
  export them.
- Photos land complete but untidy until the `photos` follow-up runs. Album copies take double space until then.
- Mail, Calendar, Contacts and Keep land as files. Importing them into Quark's own apps is later work.
- quark#904, the in-app provider import, wanted Takeout-aware handling inside Quark. This tool takes that over,
  and #904's Google parts should be closed or rescoped.

## Alternatives considered

- **Upload the zips and extract on the server.** This is the slow path the owner already hit. Each part would
  extract into its own numbered folder (`archive.go:487-505`), and since nearly every folder is scattered across
  every part, 475 partial copies of the tree would need merging. It needs twice the space until the zips are
  deleted, and it loses mtimes. A generic "extract into an existing folder, merging" feature would fix the merge.
  It would not fix the doubled bytes over the network or the space.
- **Write directly onto the drive while it is plugged into the laptop.** This is the fastest option, and it needs
  no Quark feature: mtimes are a local `Chtimes`. Quark would adopt the files at the next startup or replug. It
  lost for four reasons. It depends on Quark's private on-disk layout, which can change under the tool without
  notice. On an ext4 drive the files would belong to the laptop user, not to the `quark` service user. The
  owner's other files on that drive are offline for the whole run. And no event, ownership row or index entry
  is written until Quark happens to rescan. Revisit only if a measured API run is too slow even from the
  device itself.
- **Read Drive through the Drive API (for example rclone) instead of Takeout.** This gives better fidelity:
  exact modification times, empty folders, MD5 checksums to verify against, and a real incremental sync later.
  It lost for v1 for three reasons. It needs the owner to set up a Google Cloud OAuth client. It cannot fetch
  Google Photos originals, so Takeout is still needed. And it still needs a destination, either writing to disk
  behind Quark or a WebDAV server Quark does not have yet (quark#3700 is a design, not built). It is the better
  choice for keeping Quark in sync with a Drive that stays in use.
- **Scan every part before uploading anything** (the earlier draft). It buys a global plan that Drive does not
  need, and it requires all 950 GB on hand at once.
- **Upload sessions for large files.** They are resumable, but they stage on internal storage (quark#3970) and
  hold in-memory state that a restart drops. They are not worth a second code path for files of this size.
- **Write EXIF dates into photo copies.** It rewrites the owner's files, needs a writer for each format (HEIC
  and MP4 are hard in pure Go), and is unnecessary, because Quark's photo order already falls back to mtime.
- **Keep the zips in Quark as well.** Not built. It doubles the space for no use, since the owner keeps the parts
  wherever they choose.

## Open questions

- **Are zip times UTC or local?** Comparing a few files against their "modified" time in Drive's web view
  settles it before the first full run.
- **What is the `-5-` in the part names, and how many parts are there?** If the export is several numbered
  groups, completeness checks have to cover each group. The part count has to come from Takeout's download page.
- **Does Takeout drop files without saying so?** Nothing in a Takeout says how many files it should hold. An
  optional cross-check against a Drive API listing (paths and sizes) would answer it. It is not built until a
  missing file is suspected.
- **Photos**: does the full export include Google Photos, and do album folders stay folders or become Quark
  albums?
- **Migrating for someone else**: for one of the owner's family accounts, does the tool log in as that user, or
  does an admin upload into their home folder? This decides who owns the files.
- **Real throughput** from the laptop and from the device, measured on the first batch, decides whether the
  direct-write alternative is ever worth reopening.
