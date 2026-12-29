// Package status builds read-only migration status reports from the local manifest.
package status

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"

	"github.com/autobutler-org/quark-migrator/internal/layout"
	"github.com/autobutler-org/quark-migrator/internal/manifest"
)

// GroupSummary summarizes registered parts and numbering gaps for one Takeout <n> group.
type GroupSummary struct {
	Group        int   `json:"group"`
	PartsAdded   int   `json:"parts_added"`
	MaxPartIndex int   `json:"max_part_index"`
	MissingParts []int `json:"missing_parts,omitempty"`
}

// FailureItem describes one failed entry in the status report.
type FailureItem struct {
	Path      string `json:"path"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error"`
}

// Report holds the complete offline status snapshot for a migration.
type Report struct {
	TargetHost     string                                `json:"target_host"`
	DriveSerial    string                                `json:"drive_serial"`
	DriveTo        string                                `json:"drive_to"`
	PartsTotal     int                                   `json:"parts_total"`
	Groups         []GroupSummary                        `json:"groups"`
	States         map[manifest.State]manifest.StateStat `json:"states"`
	TotalFiles     int                                   `json:"total_files"`
	TotalBytes     int64                                 `json:"total_bytes"`
	RecentFailures []FailureItem                         `json:"recent_failures,omitempty"`
	ReportPath     string                                `json:"report_path"`
}

// Build queries db (with no network calls) and returns a migration status Report.
func Build(ctx context.Context, db *manifest.DB, stateDir string) (Report, error) {
	host, err := db.GetMeta(ctx, "host")
	if err != nil {
		return Report{}, err
	}
	serial, err := db.GetMeta(ctx, "serial")
	if err != nil {
		return Report{}, err
	}
	driveTo, err := db.GetMeta(ctx, "drive_to")
	if err != nil {
		return Report{}, err
	}
	if driveTo == "" {
		driveTo = layout.DefaultDriveTo
	}

	parts, err := db.ListParts(ctx)
	if err != nil {
		return Report{}, err
	}
	byGroup := make(map[int]map[int]bool)
	countByGroup := make(map[int]int)
	maxByGroup := make(map[int]int)
	for _, p := range parts {
		countByGroup[p.GroupNum]++
		if p.PartIndex > 0 {
			if byGroup[p.GroupNum] == nil {
				byGroup[p.GroupNum] = make(map[int]bool)
			}
			byGroup[p.GroupNum][p.PartIndex] = true
			if p.PartIndex > maxByGroup[p.GroupNum] {
				maxByGroup[p.GroupNum] = p.PartIndex
			}
		}
	}

	groupNums := make([]int, 0, len(countByGroup))
	for g := range countByGroup {
		groupNums = append(groupNums, g)
	}
	sort.Ints(groupNums)

	groups := make([]GroupSummary, 0, len(groupNums))
	for _, g := range groupNums {
		gs := GroupSummary{
			Group:        g,
			PartsAdded:   countByGroup[g],
			MaxPartIndex: maxByGroup[g],
		}
		for i := 1; i <= maxByGroup[g]; i++ {
			if !byGroup[g][i] {
				gs.MissingParts = append(gs.MissingParts, i)
			}
		}
		groups = append(groups, gs)
	}

	stats, err := db.StateStats(ctx)
	if err != nil {
		return Report{}, err
	}
	fullStats := make(map[manifest.State]manifest.StateStat, len(manifest.AllStates))
	var totalFiles int
	var totalBytes int64
	for _, s := range manifest.AllStates {
		st := stats[s]
		fullStats[s] = st
		totalFiles += st.Count
		totalBytes += st.Bytes
	}

	failed, err := db.RecentFailures(ctx, 10)
	if err != nil {
		return Report{}, err
	}
	failures := make([]FailureItem, 0, len(failed))
	for _, e := range failed {
		failures = append(failures, FailureItem{
			Path:      e.Name,
			Attempts:  e.Attempts,
			LastError: e.LastError,
		})
	}

	return Report{
		TargetHost:     host,
		DriveSerial:    serial,
		DriveTo:        driveTo,
		PartsTotal:     len(parts),
		Groups:         groups,
		States:         fullStats,
		TotalFiles:     totalFiles,
		TotalBytes:     totalBytes,
		RecentFailures: failures,
		ReportPath:     filepath.Join(stateDir, "report.txt"),
	}, nil
}

// WriteText formats r as human-readable text.
func WriteText(w io.Writer, r Report) {
	host := r.TargetHost
	if host == "" {
		host = "(not set)"
	}
	serial := r.DriveSerial
	if serial == "" {
		serial = "(not set)"
	}
	_, _ = fmt.Fprintf(w, "Target host:  %s\n", host)
	_, _ = fmt.Fprintf(w, "Drive serial: %s\n", serial)
	_, _ = fmt.Fprintf(w, "Drive folder: %s\n", r.DriveTo)
	_, _ = fmt.Fprintf(w, "Parts added:  %d\n", r.PartsTotal)
	for _, g := range r.Groups {
		if len(g.MissingParts) > 0 {
			_, _ = fmt.Fprintf(w, "  group %d: %d parts (missing: %v)\n", g.Group, g.PartsAdded, g.MissingParts)
		} else {
			_, _ = fmt.Fprintf(w, "  group %d: %d parts\n", g.Group, g.PartsAdded)
		}
	}
	_, _ = fmt.Fprintf(w, "Entries (%d files, %d bytes):\n", r.TotalFiles, r.TotalBytes)
	for _, s := range manifest.AllStates {
		st := r.States[s]
		_, _ = fmt.Fprintf(w, "  %-9s %d files (%d bytes)\n", string(s)+":", st.Count, st.Bytes)
	}
	if len(r.RecentFailures) > 0 {
		_, _ = fmt.Fprintf(w, "Recent failures (last %d):\n", len(r.RecentFailures))
		for _, f := range r.RecentFailures {
			_, _ = fmt.Fprintf(w, "  %s (attempts=%d): %s\n", f.Path, f.Attempts, f.LastError)
		}
		_, _ = fmt.Fprintf(w, "Full report:  %s\n", r.ReportPath)
	}
}

// WriteJSON encodes r as indented JSON.
func WriteJSON(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
