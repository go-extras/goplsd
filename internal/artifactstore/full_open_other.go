//go:build !windows && !darwin

package artifactstore

func classifyStoreOpenError(_ string, err error) error { return err }
