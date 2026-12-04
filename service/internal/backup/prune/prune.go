// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package prune enforces the retention policy: it deletes the archives a
// project's retention rules no longer keep.
//
// It works from the BACKUP RUN ROWS, not from an S3 listing. A row
// carries the archive's S3 key and the instant the dump finished, so the
// decision never depends on the key encoding a timestamp (the default
// path template writes RFC3339, which the compact-timestamp key parser
// does not read), and the pruner can only ever delete an object this
// service itself recorded writing. go-embedb's log and snapshots, which
// share the bucket, and anything an operator uploaded are unreachable.
package prune

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/project"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/retention"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/storage"
)

// MaxDeletesPerCall bounds one prune so a first run over a long backlog
// cannot outlive a Lambda invocation; the next completed backup (or the
// next explicit prune) continues where this one stopped.
const MaxDeletesPerCall = 200

// Mode says what an automatic prune is allowed to do.
type Mode string

const (
	// ModeOff does nothing.
	ModeOff Mode = "off"
	// ModeDryRun computes the plan and logs it; deletes nothing.
	ModeDryRun Mode = "dry-run"
	// ModeEnforce deletes.
	ModeEnforce Mode = "enforce"
)

// ParseMode reads BACKUP_RETENTION_MODE. Empty (unset) enforces the
// retention policy, which is the point of configuring one. Deleting
// backups is irreversible, so an unrecognised value fails safe to
// dry-run instead of guessing; "off" and "dry-run" opt out explicitly.
func ParseMode(s string) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ModeEnforce:
		return ModeEnforce
	case ModeOff:
		return ModeOff
	default:
		return ModeDryRun
	}
}

// Pruner applies retention to one project at a time.
type Pruner struct {
	Runs     scheduler.RunStore
	Projects project.Store
	Archive  storage.Store
	Now      func() time.Time
}

// Item is one archive judged by a prune.
type Item struct {
	RunID    string    `json:"run_id"`
	Resource string    `json:"resource"`
	Key      string    `json:"key"`
	Finished time.Time `json:"finished_at"`
	Size     int64     `json:"size"`
	KeptBy   []string  `json:"kept_by,omitempty"`
	Deleted  bool      `json:"deleted,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// Result is the outcome of one prune.
type Result struct {
	Project    string              `json:"project"`
	Policy     retention.Retention `json:"policy"`
	DryRun     bool                `json:"dry_run"`
	Kept       int                 `json:"kept"`
	Expired    []Item              `json:"expired"`
	Deleted    int                 `json:"deleted"`
	Failed     int                 `json:"failed"`
	Remaining  int                 `json:"remaining_expired"` // expired but past MaxDeletesPerCall
	FreedBytes int64               `json:"freed_bytes"`
}

// Policy resolves the retention for a project: its own config, else the
// fleet default. A policy with every rule at zero would keep only the
// newest archive, which is never what an operator meant by "no
// retention", so it falls back to the default too.
func (p *Pruner) Policy(ctx context.Context, name string) retention.Retention {
	pol := retention.Default()
	if p.Projects == nil {
		return pol
	}
	cfg, ok, err := p.Projects.Get(ctx, name)
	if err != nil || !ok {
		return pol
	}
	got := retention.Retention{
		Days: cfg.Retention.Days, Last: cfg.Retention.Last, Daily: cfg.Retention.Daily,
		Weekly: cfg.Retention.Weekly, Monthly: cfg.Retention.Monthly,
	}
	if got.IsZero() {
		return pol
	}
	return got
}

// Project prunes one project (tenant stack). Retention applies per
// database: each resource's archives are judged on their own, and the
// newest successful archive of each always survives.
func (p *Pruner) Project(ctx context.Context, name string, dryRun bool) (Result, error) {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	res := Result{Project: name, DryRun: dryRun, Policy: p.Policy(ctx, name), Expired: []Item{}}

	runs, err := p.Runs.ListBackupsByTenant(ctx, name)
	if err != nil {
		return res, fmt.Errorf("list runs: %w", err)
	}

	byResource := map[string][]backup.BackupRun{}
	for _, r := range runs {
		if r.Status != backup.StatusSucceeded || r.S3Path == "" || r.FinishedAt.IsZero() {
			continue
		}
		byResource[r.ResourceName] = append(byResource[r.ResourceName], r)
	}

	var expired []backup.BackupRun
	for _, group := range byResource {
		entries := make([]retention.Entry, 0, len(group))
		byKey := map[string]backup.BackupRun{}
		for _, r := range group {
			entries = append(entries, retention.Entry{Key: r.ID, TS: r.FinishedAt})
			byKey[r.ID] = r
		}
		for id, why := range retention.Evaluate(entries, res.Policy, now) {
			if len(why) > 0 {
				res.Kept++
				continue
			}
			expired = append(expired, byKey[id])
		}
	}

	// Oldest first, so a capped call clears the biggest backlog end.
	sort.Slice(expired, func(i, j int) bool { return expired[i].FinishedAt.Before(expired[j].FinishedAt) })

	// An object two rows point at (a retried run reusing a key) must
	// survive while ANY row still wants it.
	wanted := map[string]bool{}
	expiredID := map[string]bool{}
	for _, r := range expired {
		expiredID[r.ID] = true
	}
	for _, r := range runs {
		if r.S3Path != "" && !expiredID[r.ID] && r.Status == backup.StatusSucceeded {
			wanted[r.S3Path] = true
		}
	}

	for i, r := range expired {
		it := Item{RunID: r.ID, Resource: r.ResourceName, Key: r.S3Path, Finished: r.FinishedAt, Size: r.SizeBytes}
		if wanted[r.S3Path] || strings.HasPrefix(r.S3Path, "_meta/") {
			res.Kept++
			continue
		}
		if i >= MaxDeletesPerCall {
			res.Remaining++
			res.Expired = append(res.Expired, it)
			continue
		}
		if !dryRun {
			if err := p.delete(ctx, r, now); err != nil {
				it.Error = err.Error()
				res.Failed++
			} else {
				it.Deleted = true
				res.Deleted++
				res.FreedBytes += r.SizeBytes
			}
		}
		res.Expired = append(res.Expired, it)
	}
	return res, nil
}

// delete removes the object, then clears the row so every reader (the
// archive list, the overview counters, download) agrees it is gone. The
// object goes first: a crash between the two leaves a row pointing at
// nothing, which the next prune retries (Delete of a missing key is
// not an error on S3), never an object nobody can find.
func (p *Pruner) delete(ctx context.Context, r backup.BackupRun, now time.Time) error {
	if err := p.Archive.Delete(ctx, r.S3Path); err != nil {
		return fmt.Errorf("delete %s: %w", r.S3Path, err)
	}
	r.S3Path = ""
	r.SizeBytes = 0
	r.PrunedAt = now.UTC()
	if err := p.Runs.UpdateBackup(ctx, r); err != nil {
		return fmt.Errorf("update run %s after delete: %w", r.ID, err)
	}
	return nil
}

// Auto runs a prune in the given mode and logs the outcome. It never
// returns an error: it runs after a backup has already succeeded, and a
// retention hiccup must not turn that into a failure. Failures are
// logged and retried by the next successful backup.
func (p *Pruner) Auto(ctx context.Context, mode Mode, name string, log *slog.Logger) {
	if p == nil || mode == ModeOff {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	res, err := p.Project(ctx, name, mode != ModeEnforce)
	if err != nil {
		log.WarnContext(ctx, "retention prune failed", "project", name, "err", err)
		return
	}
	if len(res.Expired) == 0 {
		return
	}
	log.InfoContext(ctx, "retention prune",
		"project", name, "mode", string(mode), "policy", res.Policy,
		"expired", len(res.Expired), "deleted", res.Deleted, "failed", res.Failed,
		"remaining", res.Remaining, "freed_bytes", res.FreedBytes)
}
