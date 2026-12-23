package project

import (
	"strconv"
	"strings"
)

// ArchitectureFeatureKey returns the per-target setting supported by indexed
// profiles. These settings affect package selection and compiler exports.
func ArchitectureFeatureKey(arch string) string {
	switch arch {
	case "amd64":
		return "GOAMD64"
	case "arm64":
		return "GOARM64"
	default:
		return ""
	}
}

// NormalizeArchitectureFeature gives equivalent settings one spelling before
// they enter the profile identity. An unrecognized input remains the SDK's
// responsibility for native builds and is refused for indexed builds.
func NormalizeArchitectureFeature(arch, value string) (string, bool) {
	switch arch {
	case "amd64":
		switch value {
		case "v1", "v2", "v3", "v4":
			return value, true
		}
	case "arm64":
		level, suffix, hasSuffix := strings.Cut(value, ",")
		if !arm64FeatureLevel(level) {
			return "", false
		}
		var lse, crypto bool
		if hasSuffix {
			for feature := range strings.SplitSeq(suffix, ",") {
				switch feature {
				case "lse":
					lse = true
				case "crypto":
					crypto = true
				default:
					return "", false
				}
			}
		}
		// LSE is implicit from v8.1 onward.
		if lse && level == "v8.0" {
			level += ",lse"
		}
		if crypto {
			level += ",crypto"
		}
		return level, true
	}
	return "", false
}

// ArchitectureTags returns the build tags that the Go command derives from the
// setting of ArchitectureFeatureKey. An empty value means the lowest level.
func ArchitectureTags(arch, value string) []string {
	var tags []string
	levels := func(prefix string, first, last int) {
		for level := first; level <= last; level++ {
			tags = append(tags, arch+"."+prefix+strconv.Itoa(level))
		}
	}
	switch arch {
	case "amd64":
		last := 1
		if len(value) == 2 && value[0] == 'v' && value[1] >= '1' && value[1] <= '4' {
			last = int(value[1] - '0')
		}
		levels("v", 1, last)
	case "arm64":
		level, _, _ := strings.Cut(value, ",")
		if !arm64FeatureLevel(level) {
			level = "v8.0"
		}
		minor := int(level[3] - '0')
		if level[1] == '9' {
			levels("v9.", 0, minor)
			minor = min(minor+5, 9) // v9.0 includes v8.5.
		}
		levels("v8.", 0, minor)
	}
	return tags
}

func arm64FeatureLevel(level string) bool {
	return len(level) == 4 && level[0] == 'v' && level[2] == '.' && level[3] >= '0' &&
		(level[1] == '8' && level[3] <= '9' || level[1] == '9' && level[3] <= '5')
}
