//go:build !darwin

package watch

// RestartShallowScope reports that the platform has no durable shallow proof.
func (Options) RestartShallowScope() [32]byte { return [32]byte{} }

func restartShallowReadAccess(string) bool { return false }
