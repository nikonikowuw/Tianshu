package auditlog

import (
	"context"

	"github.com/google/uuid"
)

// RequestMeta carries caller network metadata for audit records.
type RequestMeta struct {
	IPAddress string
	UserAgent string
}

// Entry defines the cross-module payload for appending an immutable audit log entry.
type Entry struct {
	ActorID       *uuid.UUID
	ActorUsername string
	Action        string
	Resource      string
	ResourceID    string
	Status        string
	IPAddress     string
	UserAgent     string
	RequestID     string
	Metadata      map[string]any
}

// Recorder appends audit events without coupling business modules to the audit module.
type Recorder interface {
	Record(ctx context.Context, entry Entry) error
}
