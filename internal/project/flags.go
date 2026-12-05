package project

import (
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
)

// ModuleMode validates Go flags that can change source selection, execute a
// replacement toolchain, or enable source writes. Its returned mode follows
// Go's precedence: GOFLAGS first, explicit command flags last. Other Go build
// flags remain the selected SDK's responsibility to validate.
func ModuleMode(flags []string, environment string) (string, error) {
	selection, err := goBuildSelection(flags, environment)
	return selection.moduleMode, err
}

// EffectiveBuildTags reports the explicit Go build tags after applying
// GOFLAGS and then the profile's command-line flags.
func EffectiveBuildTags(flags []string, environment string) ([]string, error) {
	selection, err := goBuildSelection(flags, environment)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(selection.tags, " '") {
		return splitGoFlags(selection.tags)
	}
	var tags []string
	for tag := range strings.SplitSeq(selection.tags, ",") {
		if tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags, nil
}

type buildSelection struct {
	moduleMode string
	tags       string
}

func goBuildSelection(flags []string, environment string) (buildSelection, error) {
	environmentFlags, err := splitGoFlags(environment)
	if err != nil {
		return buildSelection{}, err
	}
	var selection buildSelection
	for _, group := range [][]string{environmentFlags, flags} {
		for i := 0; i < len(group); i++ {
			flag := group[i]
			if !strings.HasPrefix(flag, "-") || flag == "-" || flag == "--" {
				return buildSelection{}, registryError(contract.CodeInvalidConfiguration, nil)
			}
			name, value, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(flag, "-"), "-"), "=")
			switch name {
			case "modfile", "overlay", "toolexec", "C", "o", "pkgdir", "modcacherw", "compiler", "coverprofile", "debug-actiongraph", "debug-runtime-trace", "debug-trace":
				return buildSelection{}, registryError(contract.CodeInvalidConfiguration, nil)
			case "mod", "tags", "gcflags", "asmflags", "ldflags", "gccgoflags", "p", "buildmode", "coverpkg", "covermode", "installsuffix", "pgo":
				if !assigned {
					i++
					if i >= len(group) {
						return buildSelection{}, registryError(contract.CodeInvalidConfiguration, nil)
					}
					value = group[i]
				}
			}
			if name == "mod" {
				if value != "readonly" && value != "vendor" {
					return buildSelection{}, registryError(contract.CodeInvalidConfiguration, nil)
				}
				selection.moduleMode = value
			}
			if name == "tags" {
				selection.tags = value
			}
			if name == "gcflags" || name == "asmflags" || name == "ldflags" || name == "gccgoflags" {
				if err := validateToolFlags(value); err != nil {
					return buildSelection{}, err
				}
			}
		}
	}
	return selection, nil
}

func validateToolFlags(value string) error {
	// Go accepts either a flag list or pattern=flag-list for per-package tool
	// flags. Diagnostic output can escape -mod=readonly through these too.
	value = strings.TrimSpace(value)
	if value != "" && value[0] != '-' {
		var assigned bool
		_, value, assigned = strings.Cut(value, "=")
		if !assigned {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
	}
	flags, err := splitGoFlags(value)
	if err != nil {
		return err
	}
	for i := 0; i < len(flags); i++ {
		flag := flags[i]
		if !strings.HasPrefix(flag, "-") {
			continue
		}
		name, value, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(flag, "-"), "-"), "=")
		switch name {
		case "o", "asmhdr", "linkobj", "cpuprofile", "memprofile", "mutexprofile", "blockprofile", "traceprofile", "json", "bench", "benchmarkprofile", "capturehostobjs", "fipso", "tmpdir", "env":
			return registryError(contract.CodeInvalidConfiguration, nil)
		case "d":
			if !assigned {
				i++
				if i >= len(flags) {
					return registryError(contract.CodeInvalidConfiguration, nil)
				}
				value = flags[i]
			}
			// SSA dump output is a compiler side effect even when no explicit
			// destination is supplied.
			if strings.Contains(value, "dump") {
				return registryError(contract.CodeInvalidConfiguration, nil)
			}
		}
	}
	return nil
}

// GOFLAGS permits whole words enclosed in single or double quotes, without
// shell expansion or escaping. This follows the Go command's quoted-word
// grammar; it is not a shell parser and never executes input.
func splitGoFlags(value string) ([]string, error) {
	var words []string
	for value = strings.TrimLeft(value, " \t\r\n"); value != ""; value = strings.TrimLeft(value, " \t\r\n") {
		if value[0] == '\'' || value[0] == '"' {
			quote := value[0]
			end := strings.IndexByte(value[1:], quote)
			if end < 0 {
				return nil, registryError(contract.CodeInvalidConfiguration, nil)
			}
			words = append(words, value[1:end+1])
			value = value[end+2:]
			continue
		}
		end := strings.IndexAny(value, " \t\r\n")
		if end < 0 {
			words = append(words, value)
			break
		}
		words = append(words, value[:end])
		value = value[end:]
	}
	return words, nil
}
