package project

import "github.com/go-extras/goplsd/internal/contract"

// Conflict is safe management metadata. It exposes no paths, settings or
// environment values; the caller can inspect this ID and retry against its
// current revision.
type Conflict struct {
	ProjectID        string `json:"projectId"`
	ExpectedRevision uint64 `json:"expectedRevision,omitempty"`
	ActualRevision   uint64 `json:"actualRevision"`
	Reason           string `json:"reason"`
}

// ConflictError retains the normal contract failure while making optimistic
// concurrency details available to management adapters through errors.As.
type ConflictError struct {
	details Conflict
	cause   *contract.Error
}

func (e *ConflictError) Error() string     { return e.cause.Error() }
func (e *ConflictError) Unwrap() error     { return e.cause }
func (e *ConflictError) Details() Conflict { return e.details }

func conflict(entry diskProject, expected uint64, reason string) error {
	return &ConflictError{details: Conflict{ProjectID: entry.ID, ExpectedRevision: expected, ActualRevision: entry.Revision, Reason: reason}, cause: contract.NewError(contract.CodeConflict, contract.Identity{}, nil)}
}
