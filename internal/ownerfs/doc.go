// Package ownerfs implements native Windows owner-only security descriptors.
// Unix callers use mode and UID checks instead; path-based checks alone do not
// promise protection against concurrent path substitution.
package ownerfs
