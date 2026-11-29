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
	environmentFlags, err := splitGoFlags(environment)
	if err != nil {
		return "", err
	}
	mode := ""
	for _, group := range [][]string{environmentFlags, flags} {
		for i := 0; i < len(group); i++ {
			flag := group[i]
			if !strings.HasPrefix(flag, "-") || flag == "-" || flag == "--" {
				return "", registryError(contract.CodeInvalidConfiguration, nil)
			}
			name, value, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(flag, "-"), "-"), "=")
			switch name {
			case "modfile", "overlay", "toolexec", "C", "o", "pkgdir", "modcacherw", "compiler", "coverprofile":
				return "", registryError(contract.CodeInvalidConfiguration, nil)
			case "mod", "tags", "gcflags", "asmflags", "ldflags", "p", "buildvcs", "buildmode", "coverpkg":
				if !assigned {
					i++
					if i >= len(group) {
						return "", registryError(contract.CodeInvalidConfiguration, nil)
					}
					value = group[i]
				}
			}
			if name == "mod" {
				if value != "readonly" && value != "vendor" {
					return "", registryError(contract.CodeInvalidConfiguration, nil)
				}
				mode = value
			}
		}
	}
	return mode, nil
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
