package project

import "github.com/go-extras/goplsd/internal/contract"

// CommittedError means atomic replacement published the operation's returned
// Project, but durability or subsequent cleanup could not be confirmed. The
// operation must not be retried as though its original revision still existed.
// Management owners must retire affected leases even while reporting the error.
// Errors before replacement never have this type.
type CommittedError struct{ cause *contract.Error }

func (e *CommittedError) Error() string { return e.cause.Error() }
func (e *CommittedError) Unwrap() error { return e.cause }
