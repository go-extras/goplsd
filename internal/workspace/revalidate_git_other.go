//go:build !darwin

package workspace

func platformGitAnchor(string) (gitAnchorObservation, bool) { return gitAnchorObservation{}, false }

func platformGitMarker(string) (gitAnchorObservation, bool) { return gitAnchorObservation{}, false }

func supportsGitAnchor(string) bool { return false }
