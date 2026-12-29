package layout

import (
	"errors"
	"testing"
)

func TestMapPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		src          string
		opts         Options
		wantDest     string
		wantRootDir  string
		wantFileName string
		wantReplaced bool
	}{
		{
			name:         "drive default destination",
			src:          "Takeout/Drive/Taxes/2025.pdf",
			opts:         Options{Filesystem: "ext4"},
			wantDest:     "/Google Drive/Taxes/2025.pdf",
			wantRootDir:  "Google Drive/Taxes",
			wantFileName: "2025.pdf",
		},
		{
			name:         "drive at root slash",
			src:          "Takeout/Drive/Notes.txt",
			opts:         Options{DriveTo: "/", Filesystem: "ext4"},
			wantDest:     "/Notes.txt",
			wantRootDir:  "",
			wantFileName: "Notes.txt",
		},
		{
			name:         "drive custom folder",
			src:          "Takeout/Drive/Work/Deck.pptx",
			opts:         Options{DriveTo: "/Imported/Drive", Filesystem: "ext4"},
			wantDest:     "/Imported/Drive/Work/Deck.pptx",
			wantRootDir:  "Imported/Drive/Work",
			wantFileName: "Deck.pptx",
		},
		{
			name:         "other product preserved as-is",
			src:          "Takeout/Google Photos/Photos from 2024/IMG_0001.JPG",
			opts:         Options{Filesystem: "ext4"},
			wantDest:     "/Google Takeout/Google Photos/Photos from 2024/IMG_0001.JPG",
			wantRootDir:  "Google Takeout/Google Photos/Photos from 2024",
			wantFileName: "IMG_0001.JPG",
		},
		{
			name:         "localized product preserved as-is",
			src:          "Takeout/Fotos de Google/2024/foto.jpg",
			opts:         Options{Filesystem: "ext4"},
			wantDest:     "/Google Takeout/Fotos de Google/2024/foto.jpg",
			wantRootDir:  "Google Takeout/Fotos de Google/2024",
			wantFileName: "foto.jpg",
		},
		{
			name:         "outside Takeout directory",
			src:          "archive_browser.html",
			opts:         Options{Filesystem: "ext4"},
			wantDest:     "/Google Takeout/archive_browser.html",
			wantRootDir:  "Google Takeout",
			wantFileName: "archive_browser.html",
		},
		{
			name:         "non-ASCII names unchanged",
			src:          "Takeout/Drive/日本語/café résumé.pdf",
			opts:         Options{Filesystem: "exfat"},
			wantDest:     "/Google Drive/日本語/café résumé.pdf",
			wantRootDir:  "Google Drive/日本語",
			wantFileName: "café résumé.pdf",
		},
		{
			name:         "ext4 keeps special characters",
			src:          `Takeout/Drive/Q&A: "what?" <1> | *test*.txt`,
			opts:         Options{Filesystem: "ext4"},
			wantDest:     `/Google Drive/Q&A: "what?" <1> | *test*.txt`,
			wantRootDir:  "Google Drive",
			wantFileName: `Q&A: "what?" <1> | *test*.txt`,
		},
		{
			name:         "exfat replaces every forbidden character",
			src:          `Takeout/Drive/a"b*c:d<e>f?g|h.txt`,
			opts:         Options{Filesystem: "exfat"},
			wantDest:     "/Google Drive/a_b_c_d_e_f_g_h.txt",
			wantRootDir:  "Google Drive",
			wantFileName: "a_b_c_d_e_f_g_h.txt",
			wantReplaced: true,
		},
		{
			name:         "vfat replaces trailing dot and space",
			src:          "Takeout/Drive/Folder. /Notes.. ",
			opts:         Options{Filesystem: "vfat"},
			wantDest:     "/Google Drive/Folder__/Notes___",
			wantRootDir:  "Google Drive/Folder__",
			wantFileName: "Notes___",
			wantReplaced: true,
		},
		{
			name:         "ntfs replaces control characters",
			src:          "Takeout/Drive/bad\x01name\x1f.txt",
			opts:         Options{Filesystem: "ntfs"},
			wantDest:     "/Google Drive/bad_name_.txt",
			wantRootDir:  "Google Drive",
			wantFileName: "bad_name_.txt",
			wantReplaced: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := MapPath(tc.src, tc.opts)
			if err != nil {
				t.Fatalf("MapPath(%q) returned error: %v", tc.src, err)
			}
			if got.DestPath != tc.wantDest {
				t.Errorf("DestPath = %q, want %q", got.DestPath, tc.wantDest)
			}
			if got.RootDir != tc.wantRootDir {
				t.Errorf("RootDir = %q, want %q", got.RootDir, tc.wantRootDir)
			}
			if got.FileName != tc.wantFileName {
				t.Errorf("FileName = %q, want %q", got.FileName, tc.wantFileName)
			}
			if got.Replaced != tc.wantReplaced {
				t.Errorf("Replaced = %v, want %v (reasons=%v)", got.Replaced, tc.wantReplaced, got.Reasons)
			}
		})
	}
}

func TestValidateTakeoutPathRejectsUnsafe(t *testing.T) {
	t.Parallel()

	bad := []string{
		"",
		"/etc/passwd",
		"Takeout/../secret",
		"Takeout/Drive/..",
		`Takeout\Drive\file.txt`,
		"Takeout//Drive/file.txt",
		"Takeout/./Drive/file.txt",
	}
	for _, p := range bad {
		if _, err := MapPath(p, Options{}); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("MapPath(%q): got err %v, want ErrInvalidPath", p, err)
		}
	}
}

func TestResolveCollisionsDeterministicAcrossParts(t *testing.T) {
	t.Parallel()

	m1, err := MapPath("Takeout/Drive/Docs/Readme.txt", Options{Filesystem: "exfat"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := MapPath("Takeout/Drive/Docs/readme.txt", Options{Filesystem: "exfat"})
	if err != nil {
		t.Fatal(err)
	}

	// Order A: [m1, m2] vs Order B: [m2, m1] must produce identical destinations per source path.
	resA := ResolveCollisions([]Mapping{m1, m2}, "exfat")
	resB := ResolveCollisions([]Mapping{m2, m1}, "exfat")

	bySource := func(ms []Mapping) map[string]Mapping {
		out := make(map[string]Mapping, len(ms))
		for _, m := range ms {
			out[m.SourcePath] = m
		}
		return out
	}

	mapA, mapB := bySource(resA), bySource(resB)
	if mapA[m1.SourcePath].DestPath != mapB[m1.SourcePath].DestPath {
		t.Fatalf("non-deterministic destination for %q: %q vs %q", m1.SourcePath, mapA[m1.SourcePath].DestPath, mapB[m1.SourcePath].DestPath)
	}
	if mapA[m2.SourcePath].DestPath != mapB[m2.SourcePath].DestPath {
		t.Fatalf("non-deterministic destination for %q: %q vs %q", m2.SourcePath, mapA[m2.SourcePath].DestPath, mapB[m2.SourcePath].DestPath)
	}
	if mapA[m1.SourcePath].DestPath == mapA[m2.SourcePath].DestPath {
		t.Fatalf("collision not resolved: both mapped to %q", mapA[m1.SourcePath].DestPath)
	}
	if !mapA[m2.SourcePath].Replaced {
		t.Errorf("expected second entry %q to be marked Replaced", m2.SourcePath)
	}

	// On ext4, both stay untouched.
	resExt4 := ResolveCollisions([]Mapping{m1, m2}, "ext4")
	if resExt4[0].DestPath != "/Google Drive/Docs/Readme.txt" || resExt4[1].DestPath != "/Google Drive/Docs/readme.txt" {
		t.Fatalf("ext4 unexpectedly modified paths: %+v", resExt4)
	}
}
