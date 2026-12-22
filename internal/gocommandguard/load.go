package gocommandguard

import (
	"errors"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
)

// PackageLoadError associates bounded Go diagnostics with a fixed public code.
// The caller wraps the private cause with its normal contract error and identity.
func PackageLoadError(detail string, cause error) error {
	return &packageLoadError{cause: cause, code: classifyPackageLoad(detail)}
}

type packageLoadError struct {
	cause error
	code  contract.Code
}

func (e *packageLoadError) Error() string { return e.cause.Error() }
func (e *packageLoadError) Unwrap() error { return e.cause }

// PackageLoadCode selects the diagnostic category or the ordinary load failure.
func PackageLoadCode(err error) contract.Code {
	if diagnostic, ok := errors.AsType[*packageLoadError](err); ok {
		return diagnostic.code
	}
	return contract.CodeWorkspaceLoadFailed
}

func classifyPackageLoad(detail string) contract.Code {
	detail = strings.ToLower(detail)
	switch {
	case strings.Contains(detail, "go: updates to go.sum needed, but go.sum is part of the overlay"):
		return contract.CodeWorkspaceChecksumMissing
	case strings.Contains(detail, " requires go >= ") && strings.Contains(detail, "gotoolchain=local)"):
		// The frozen launcher cannot switch to the declared toolchain.
		return contract.CodeToolchainUnavailable
	case strings.Contains(detail, "failed to initialize build cache"),
		strings.Contains(detail, "could not create module cache"),
		strings.Contains(detail, "gocache is disabled"),
		strings.Contains(detail, "gopath is not set"):
		return contract.CodeCacheUnavailable
	}
	for _, marker := range []string{
		"missing go.sum entry",
		"module lookup disabled",
		"cannot find module providing package",
		"no required module provides package",
	} {
		if strings.Contains(detail, marker) {
			return contract.CodeModuleInputsUnavailable
		}
	}
	return contract.CodeWorkspaceLoadFailed
}
