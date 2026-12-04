// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package tenant

import "time"

// Record is one tenant row — one `(consumer-stack, version)` pair.
//
// The plugin's push-register call produces the StackName / Version /
// Resources fields; the service fills in CreatedAt / LastSeenAt.
//
// Real components (Backup, Monitoring, …) would add per-type fields:
// Backup.ScheduleHint, Monitoring.MetricsEndpoint, etc. The backup just
// records the shape.
type Record struct {
	StackName  string     `bson:"stackName" json:"stackName"`
	Version    string     `bson:"version" json:"version"`
	Resources  []Resource `bson:"resources" json:"resources"`
	OrgID      string     `bson:"orgId,omitempty" json:"orgId,omitempty"`
	CreatedAt  time.Time  `bson:"createdAt" json:"createdAt"`
	LastSeenAt time.Time  `bson:"lastSeenAt" json:"lastSeenAt"`

	// IntervalMinutes is how often this tenant is backed up.
	//
	// Zero means "use the service default" (api.DefaultIntervalMinutes,
	// 4 h) — NOT "never". Zero is what every record written before this
	// field existed carries, and reading it as disabled would silently
	// stop backing up every already-registered tenant.
	//
	// Due-ness is computed against the RUN HISTORY rather than a
	// `lastRunAt` stored here, so there is no second source of truth to
	// drift and no migration for existing records.
	IntervalMinutes int  `bson:"intervalMinutes,omitempty" json:"intervalMinutes,omitempty"`
	SoftDeleted     bool `bson:"softDeleted,omitempty" json:"softDeleted,omitempty"`

	// Project is the SC project this tenant is bound to: the project claim
	// of its first tenant op signed with a project key. Set only by the
	// service, kept across soft delete, removed with the row on hard delete.
	Project string `bson:"project,omitempty" json:"project,omitempty"`

	// PendingResources is request-only: the consumer's uses: entries the
	// plugin had not seen yet (SC core walks uses: in map order). Existing
	// resources of those clusters are kept. Never stored.
	PendingResources []string `bson:"-" json:"pendingResources,omitempty"`
}

// Resource describes one sibling resource the consumer has (DB, S3, …).
// For the backup, this is a pass-through — the service doesn't act on it.
// Real components (Backup) would parse the `connection.*` family to
// reach the DB.
type Resource struct {
	Type       string            `bson:"type" json:"type"`
	Name       string            `bson:"name" json:"name"`
	Connection map[string]string `bson:"connection,omitempty" json:"connection,omitempty"`
}
