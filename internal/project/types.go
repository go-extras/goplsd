// Package project persists registration intent independently of live analysis.
package project

import "encoding/json"

// Profile stores explicit, validated configuration, never an inherited environment.
type Profile struct {
	Go         string                     `json:"go,omitempty"`
	GOOS       string                     `json:"goos,omitempty"`
	GOARCH     string                     `json:"goarch,omitempty"`
	CGO        string                     `json:"cgo,omitempty"`
	GOWORK     string                     `json:"gowork,omitempty"`
	IndexTests bool                       `json:"indexTests,omitempty"`
	Tags       []string                   `json:"tags,omitempty"`
	BuildFlags []string                   `json:"buildFlags,omitempty"`
	Env        map[string]string          `json:"env,omitempty"`
	Settings   map[string]json.RawMessage `json:"settings,omitempty"`
}

// Config describes one registration. Directory filters are context-relative.
// External dependencies may be read, but never become edit roots implicitly.
type Config struct {
	Name               string             `json:"name"`
	Root               string             `json:"root"`
	Discovery          string             `json:"discovery"`
	DefaultProfile     string             `json:"defaultProfile"`
	Profiles           map[string]Profile `json:"profiles,omitempty"`
	DirectoryFilters   []string           `json:"directoryFilters,omitempty"`
	PermittedEditRoots []string           `json:"permittedEditRoots,omitempty"`
}

// Project is a detached registry snapshot. Available is computed, not persisted.
type Project struct {
	Config
	ID           string `json:"id"`
	ResolvedRoot string `json:"resolvedRoot"`
	Revision     uint64 `json:"revision"`
	Available    bool   `json:"available"`
}

// Redacted returns a detached management snapshot. Explicit configuration is
// retained internally; arbitrary environment, flag, and analysis-setting values
// are never copied into status output. Updates use the caller's original file.
func (p Project) Redacted() Project {
	p.DirectoryFilters = append([]string(nil), p.DirectoryFilters...)
	p.PermittedEditRoots = append([]string(nil), p.PermittedEditRoots...)
	profiles := make(map[string]Profile, len(p.Profiles))
	for name, profile := range p.Profiles {
		profile.Tags = append([]string(nil), profile.Tags...)
		profile.BuildFlags = make([]string, len(profile.BuildFlags))
		for i := range profile.BuildFlags {
			profile.BuildFlags[i] = "<redacted>"
		}
		environment := make(map[string]string, len(profile.Env))
		for key := range profile.Env {
			environment[key] = "<redacted>"
		}
		profile.Env = environment
		settings := make(map[string]json.RawMessage, len(profile.Settings))
		for key := range profile.Settings {
			settings[key] = json.RawMessage(`"<redacted>"`)
		}
		profile.Settings = settings
		profiles[name] = profile
	}
	p.Profiles = profiles
	return p
}
