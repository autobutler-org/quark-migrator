// Package layout maps Google Takeout archive paths to Quark destination paths
// and applies deterministic filesystem-safe renaming when required.
package layout

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

// DefaultDriveTo is the default Quark destination folder for Takeout/Drive/.
const DefaultDriveTo = "/Google Drive"

// DefaultTakeoutRoot is the Quark destination folder for non-Drive Takeout products.
const DefaultTakeoutRoot = "/Google Takeout"

// Options controls Takeout-to-Quark path mapping.
type Options struct {
	// DriveTo is the destination prefix for Takeout/Drive/* entries.
	// Defaults to DefaultDriveTo when empty. "/" is allowed.
	DriveTo string
	// Filesystem is the target drive's filesystem type (e.g. "ext4", "exfat", "vfat", "ntfs").
	Filesystem string
}

// Mapping holds the mapped destination for a single Takeout entry.
type Mapping struct {
	SourcePath string
	DestPath   string
	RootDir    string
	FileName   string
	Replaced   bool
	Reasons    []string
}

// ErrInvalidPath is returned when a Takeout archive path escapes or is malformed.
var ErrInvalidPath = errors.New("invalid takeout path")

// IsCaseInsensitiveFS reports whether fs folds ASCII case and restricts Windows/FAT characters.
func IsCaseInsensitiveFS(fs string) bool {
	switch strings.ToLower(strings.TrimSpace(fs)) {
	case "exfat", "vfat", "fat32", "fat", "msdos", "ntfs":
		return true
	default:
		return false
	}
}

// ValidateTakeoutPath checks that raw is a safe relative POSIX path with no traversal or backslashes.
func ValidateTakeoutPath(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if strings.HasPrefix(raw, "/") {
		return fmt.Errorf("%w: absolute path %q", ErrInvalidPath, raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return fmt.Errorf("%w: backslash in %q", ErrInvalidPath, raw)
	}
	if strings.ContainsRune(raw, 0) {
		return fmt.Errorf("%w: NUL byte in %q", ErrInvalidPath, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: illegal segment %q in %q", ErrInvalidPath, seg, raw)
		}
	}
	return nil
}

// MapPath maps one Takeout archive path to its Quark destination path.
func MapPath(takeoutPath string, opts Options) (Mapping, error) {
	if err := ValidateTakeoutPath(takeoutPath); err != nil {
		return Mapping{}, err
	}

	driveTo := opts.DriveTo
	if driveTo == "" {
		driveTo = DefaultDriveTo
	}
	driveTo = normalizePrefix(driveTo)

	var dest string
	switch {
	case strings.HasPrefix(takeoutPath, "Takeout/Drive/"):
		rest := strings.TrimPrefix(takeoutPath, "Takeout/Drive/")
		dest = joinPrefix(driveTo, rest)
	case strings.HasPrefix(takeoutPath, "Takeout/"):
		rest := strings.TrimPrefix(takeoutPath, "Takeout/")
		dest = joinPrefix(DefaultTakeoutRoot, rest)
	default:
		dest = joinPrefix(DefaultTakeoutRoot, takeoutPath)
	}

	replaced := false
	var reasons []string
	if IsCaseInsensitiveFS(opts.Filesystem) {
		var sanReasons []string
		dest, sanReasons = sanitizePath(dest)
		if len(sanReasons) > 0 {
			replaced = true
			reasons = append(reasons, sanReasons...)
		}
	}

	rootDir, fileName := SplitUploadTarget(dest)
	return Mapping{
		SourcePath: takeoutPath,
		DestPath:   dest,
		RootDir:    rootDir,
		FileName:   fileName,
		Replaced:   replaced,
		Reasons:    reasons,
	}, nil
}

// ResolveCollisions resolves case-fold collisions across a set of mappings on case-insensitive
// filesystems. The result is deterministic regardless of input ordering.
func ResolveCollisions(mappings []Mapping, filesystem string) []Mapping {
	out := make([]Mapping, len(mappings))
	copy(out, mappings)
	if !IsCaseInsensitiveFS(filesystem) {
		return out
	}

	// Process indices in deterministic order of (lowercase dest, original source path)
	// so the same manifest always produces identical collision suffixes.
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := out[order[i]], out[order[j]]
		la, lb := strings.ToLower(a.DestPath), strings.ToLower(b.DestPath)
		if la != lb {
			return la < lb
		}
		if a.DestPath != b.DestPath {
			return a.DestPath < b.DestPath
		}
		return a.SourcePath < b.SourcePath
	})

	used := make(map[string]struct{}, len(out))
	for _, idx := range order {
		m := out[idx]
		lower := strings.ToLower(m.DestPath)
		if _, exists := used[lower]; !exists {
			used[lower] = struct{}{}
			continue
		}

		// Deterministic suffix derived from the source path, with counter fallback if still taken.
		dir := path.Dir(m.DestPath)
		base := path.Base(m.DestPath)
		ext := path.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		tag := shortHash(m.SourcePath)

		candidate := joinPrefix(dir, fmt.Sprintf("%s (%s)%s", stem, tag, ext))
		for n := 2; ; n++ {
			if _, exists := used[strings.ToLower(candidate)]; !exists {
				break
			}
			candidate = joinPrefix(dir, fmt.Sprintf("%s (%s-%d)%s", stem, tag, n, ext))
		}
		used[strings.ToLower(candidate)] = struct{}{}
		m.DestPath = candidate
		m.RootDir, m.FileName = SplitUploadTarget(candidate)
		m.Replaced = true
		m.Reasons = append(m.Reasons, "case-fold collision")
		out[idx] = m
	}

	return out
}

// SplitUploadTarget splits a leading-slash Quark path into the rootDir and fileName
// expected by Quark's multipart upload endpoint.
func SplitUploadTarget(destPath string) (rootDir, fileName string) {
	cleaned := strings.TrimPrefix(path.Clean("/"+destPath), "/")
	if cleaned == "" || cleaned == "." {
		return "", ""
	}
	idx := strings.LastIndex(cleaned, "/")
	if idx < 0 {
		return "", cleaned
	}
	return cleaned[:idx], cleaned[idx+1:]
}

func normalizePrefix(p string) string {
	cleaned := path.Clean("/" + p)
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimSuffix(cleaned, "/")
}

func joinPrefix(prefix, rest string) string {
	if prefix == "/" || prefix == "" {
		return "/" + strings.TrimPrefix(rest, "/")
	}
	return strings.TrimSuffix(prefix, "/") + "/" + strings.TrimPrefix(rest, "/")
}

func sanitizePath(p string) (string, []string) {
	trimmed := strings.TrimPrefix(p, "/")
	segs := strings.Split(trimmed, "/")
	var reasons []string
	changed := false
	for i, seg := range segs {
		newSeg, segReasons := sanitizeSegment(seg)
		if newSeg != seg {
			changed = true
			segs[i] = newSeg
			reasons = append(reasons, segReasons...)
		}
	}
	if !changed {
		return p, nil
	}
	return "/" + strings.Join(segs, "/"), reasons
}

func sanitizeSegment(seg string) (string, []string) {
	var b strings.Builder
	b.Grow(len(seg))
	hadForbidden := false
	for _, r := range seg {
		if isForbiddenWindowsRune(r) {
			b.WriteByte('_')
			hadForbidden = true
		} else {
			b.WriteRune(r)
		}
	}
	out := b.String()

	hadTrailing := false
	trimmed := strings.TrimRight(out, ". ")
	if len(trimmed) < len(out) {
		hadTrailing = true
		out = trimmed + strings.Repeat("_", len(out)-len(trimmed))
	}

	var reasons []string
	if hadForbidden {
		reasons = append(reasons, "forbidden character")
	}
	if hadTrailing {
		reasons = append(reasons, "trailing dot or space")
	}
	return out, reasons
}

func isForbiddenWindowsRune(r rune) bool {
	if r < 0x20 || r == 0x7f {
		return true
	}
	switch r {
	case '"', '*', ':', '<', '>', '?', '\\', '|':
		return true
	default:
		return false
	}
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:3])
}
