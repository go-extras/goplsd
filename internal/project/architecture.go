package project

import "strings"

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

func arm64FeatureLevel(level string) bool {
	return len(level) == 4 && level[0] == 'v' && level[2] == '.' && level[3] >= '0' &&
		(level[1] == '8' && level[3] <= '9' || level[1] == '9' && level[3] <= '5')
}
