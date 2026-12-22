package contract

// Remediation returns fixed guidance for clients and doctor. It accepts a
// public code only, so no launcher paths or backend output enter the response.
func Remediation(code Code) string {
	switch code {
	case CodeInvalidConfiguration:
		return "Check the explicit Go executable, profile name and configuration types; use an installed local Go toolchain."
	case CodeUnknownContext:
		return "Register the checkout with project add, or obtain a current context ID from context list."
	case CodeUnavailableRoot:
		return "Mount or restore the selected checkout and check go.mod/go.work; choose --root explicitly."
	case CodeAmbiguousContext:
		return "Choose one --root or --context from the reported choices."
	case CodeUnsupportedBackend:
		return "Build the pinned private backend and select its matching manifest; stock gopls is for comparison only."
	case CodeWorkspaceLoadFailed:
		return "Check go.mod, go.work and local replacements. Restore missing dependencies, then retry the attachment."
	case CodeCacheUnavailable:
		return "Restore the selected cache volume or reinstall/update with the intended Go SDK and cache paths; then rerun doctor."
	case CodeModuleInputsUnavailable:
		return "Check go.sum and populate the selected GOMODCACHE with the required versions. Run goplsd doctor to verify the result."
	case CodeToolchainUnavailable:
		return "Select a Go SDK with --go or the profile's go setting that is at least as new as the Go version required by go.mod, go.work or a dependency. A toolchain fetched by GOTOOLCHAIN=auto is under GOMODCACHE/golang.org/toolchain@*/bin/go."
	case CodeWorkspaceChecksumMissing:
		return "Restore the required go.work.sum entries with a trusted Go command in a workspace member, then retry the attachment."
	case CodeStaleGeneration:
		return "Reconnect to resolve the current checkout incarnation, workspace configuration and backend epoch."
	case CodePermissionDenied:
		return "Use an owned private runtime directory and an operation confined to the context edit roots."
	case CodeOverloaded, CodeResourceExhausted:
		return "Inspect status limits; close idle clients or raise an explicit service budget."
	case CodeTimeout:
		return "Check service load, deadlines and access to GOCACHE and GOMODCACHE. Look for an OS access prompt before retrying."
	default:
		return "Inspect status and the redacted support bundle; restart only the affected backend shard."
	}
}
