// Package state persists deployment records and per-repo poll state to the local filesystem as JSON files.
package state

import (
	"strings"
	"time"
)

type DeploymentStatus string

const (
	StatusPending   DeploymentStatus = "pending"
	StatusRunning   DeploymentStatus = "running"
	StatusSuccess   DeploymentStatus = "success"
	StatusFailed    DeploymentStatus = "failed"
	StatusSkipped   DeploymentStatus = "skipped"
	StatusCancelled DeploymentStatus = "cancelled"
)

// Reports whether the run reached the host. Only executed runs become the
// latest deployment of their target.
func (status DeploymentStatus) Executed() bool {
	return status == StatusRunning || status == StatusSuccess || status == StatusFailed
}

// Reports whether the run has finished and its record and log will not change.
func (status DeploymentStatus) Terminal() bool {
	return status == StatusSuccess || status == StatusFailed || status == StatusSkipped || status == StatusCancelled
}

type RunKind string

const (
	KindDeploy   RunKind = ""
	KindTeardown RunKind = "teardown"
)

type Deployment struct {
	ID            string           `json:"id"`
	Kind          RunKind          `json:"kind,omitempty"`
	Project       string           `json:"project"`
	Host          string           `json:"host"`
	CommitSha     string           `json:"commit_sha"`
	Branch        string           `json:"branch"`
	Status        DeploymentStatus `json:"status"`
	TriggerSource string           `json:"trigger_source,omitempty"`
	Pull          bool             `json:"pull,omitempty"`
	// The release a rollback restores.
	ReleaseID    string     `json:"release_id,omitempty"`
	QueuedAt     time.Time  `json:"queued_at,omitzero"`
	StartedAt    time.Time  `json:"started_at,omitzero"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	Error        string     `json:"error,omitempty"`
	ReportToken  string     `json:"report_token,omitempty"`
	ReportStatus string     `json:"report_status,omitempty"`
	ReportError  string     `json:"report_error,omitempty"`
}

// Returns what started the run, marked when it pulled images.
func (deployment *Deployment) Trigger() string {
	if !deployment.Pull {
		return deployment.TriggerSource
	}
	if deployment.TriggerSource == "" {
		return "pull"
	}
	return deployment.TriggerSource + "+pull"
}

// Prefix of the error of a run that ended because the daemon stopped.
const interruptedPrefix = "interrupted: "

// Reports whether the daemon stopped before the run finished.
func (deployment *Deployment) Interrupted() bool {
	return deployment.Status == StatusCancelled || strings.HasPrefix(deployment.Error, interruptedPrefix)
}

// Returns when the run was queued, or when it started for records that
// predate queue tracking.
func (deployment *Deployment) RecordedAt() time.Time {
	if !deployment.QueuedAt.IsZero() {
		return deployment.QueuedAt
	}
	return deployment.StartedAt
}

func (deployment *Deployment) Clone() *Deployment {
	clone := *deployment
	if deployment.CompletedAt != nil {
		completedAt := *deployment.CompletedAt
		clone.CompletedAt = &completedAt
	}
	return &clone
}

type RepoState struct {
	Repo            string     `json:"repo"`
	Branch          string     `json:"branch"`
	LastSeenSha     string     `json:"last_seen_sha,omitempty"`
	LastDeployedSha string     `json:"last_deployed_sha,omitempty"`
	LastPolledAt    *time.Time `json:"last_polled_at,omitempty"`
	TriggerSource   string     `json:"trigger_source,omitempty"`
	LastDeliveryID  string     `json:"last_delivery_id,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
}
