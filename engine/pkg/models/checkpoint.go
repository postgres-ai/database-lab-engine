/*
2026 © Postgres.ai
*/

package models

// Checkpoint describes a crash-consistent ZFS snapshot of a running clone's dataset that the clone can be rewound to.
type Checkpoint struct {
	Name        string     `json:"name"`
	SnapshotID  string     `json:"snapshotId"`
	CloneID     string     `json:"cloneId"`
	Dataset     string     `json:"dataset"`
	CreatedAt   *LocalTime `json:"createdAt"`
	Message     string     `json:"message,omitempty"`
	Auto        bool       `json:"auto"`
	PGMajor     string     `json:"pgMajor,omitempty"`
	DataStateAt *LocalTime `json:"dataStateAt,omitempty"`
	DurationMs  int64      `json:"durationMs,omitempty"`
}

// CheckpointCreateRequest describes a request to take a checkpoint of a clone.
type CheckpointCreateRequest struct {
	Name    string `json:"name"`
	Message string `json:"message,omitempty"`
	Auto    bool   `json:"auto,omitempty"`
}

// CheckpointRewindResponse describes the result of rewinding a clone to a checkpoint.
// The connection parameters are the ones the clone had before the rewind.
type CheckpointRewindResponse struct {
	CloneID          string     `json:"cloneId"`
	Checkpoint       Checkpoint `json:"checkpoint"`
	RewindDurationMs int64      `json:"rewindDurationMs"`
	DSN              string     `json:"dsn"`
	Host             string     `json:"host"`
	Port             string     `json:"port"`
	Status           Status     `json:"status"`
}
