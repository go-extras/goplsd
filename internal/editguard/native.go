package editguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

var hunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@(?:.*)$`)

// ValidateNative leaves every native content block byte-for-byte unchanged.
// Unified diff headers are interpreted only outside hunks: deleted source text
// that happens to begin with "--- " is never mistaken for a second filename.
func ValidateNative(ctx context.Context, policy Policy, name string, result *mcp.CallToolResult) (*Proposal, error) {
	return ValidateNativeDocuments(ctx, policy, name, result, nil)
}

// ValidateNativeDocuments binds native unified-diff proposals to the explicitly
// attached editor's versions and content while keeping saved-file preconditions
// for every target not open in that editor. Native result content is unchanged.
func ValidateNativeDocuments(ctx context.Context, policy Policy, name string, result *mcp.CallToolResult, documents map[string]Document) (*Proposal, error) {
	effect, err := Classify(name)
	if err != nil {
		return nil, err
	}
	if effect != ProposalOnly || result == nil || result.IsError {
		return nil, nil
	}
	v, err := newValidator(policy)
	if err != nil {
		return nil, err
	}
	v.documents = documents
	bytes := 0
	for _, block := range result.Content {
		text, ok := block.(*mcp.TextContent)
		if !ok {
			return nil, v.failure(contract.CodeUnsupportedBackend, nil)
		}
		bytes += len(text.Text)
		if bytes > policy.MaxBytes {
			return nil, v.failure(contract.CodeResourceExhausted, nil)
		}
		if err := v.unified(ctx, text.Text); err != nil {
			return nil, err
		}
	}
	return v.proposal(), nil
}

func (v *validator) unified(ctx context.Context, text string) error {
	lines := strings.Split(text, "\n")
	oldRemaining, newRemaining := 0, 0
	hasHeader := false
	for i := 0; i < len(lines); i++ {
		if err := ctx.Err(); err != nil {
			return v.failure(contract.CodeCancelled, err)
		}
		line := lines[i]
		if oldRemaining != 0 || newRemaining != 0 {
			if line == `\ No newline at end of file` {
				continue
			}
			if line == "" {
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			switch line[0] {
			case ' ':
				oldRemaining--
				newRemaining--
			case '-':
				oldRemaining--
			case '+':
				newRemaining--
			default:
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			if oldRemaining < 0 || newRemaining < 0 {
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			oldPath, newPath := strings.TrimPrefix(line, "--- "), strings.TrimPrefix(lines[i+1], "+++ ")
			i++
			if oldPath == "/dev/null" && newPath == "/dev/null" {
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			if oldPath != "/dev/null" {
				if _, err := v.nativeFile(ctx, oldPath, false); err != nil {
					return err
				}
			}
			if newPath != "/dev/null" && newPath != oldPath {
				if _, err := v.nativeFile(ctx, newPath, oldPath != newPath); err != nil {
					return err
				}
			}
			hasHeader = true
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			return v.failure(contract.CodeUnsupportedBackend, nil)
		}
		if strings.HasPrefix(line, "@@") {
			match := hunkHeader.FindStringSubmatch(line)
			if !hasHeader || match == nil {
				return v.failure(contract.CodeUnsupportedBackend, nil)
			}
			counts := []*int{&oldRemaining, &newRemaining}
			for j, target := range counts {
				*target = 1
				if match[j+1] != "" {
					count, err := strconv.Atoi(match[j+1])
					if err != nil || count > len(lines) {
						return v.failure(contract.CodeUnsupportedBackend, err)
					}
					*target = count
				}
			}
		}
	}
	if oldRemaining != 0 || newRemaining != 0 {
		return v.failure(contract.CodeUnsupportedBackend, nil)
	}
	return nil
}

func (v *validator) nativeFile(ctx context.Context, path string, missing bool) ([]byte, error) {
	resolved, err := v.target(path, true)
	if err != nil {
		return nil, err
	}
	uri := watch.PathURI(resolved)
	document, ok := v.documents[uri]
	if !ok {
		document, ok = v.documents[watch.PathURI(path)]
	}
	if !ok {
		return v.disk(ctx, path, missing)
	}
	if len(document.Content) > v.policy.MaxBytes {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	if len(v.preconditions) >= v.policy.MaxFiles {
		if _, exists := v.preconditions[uri]; !exists {
			return nil, v.failure(contract.CodeResourceExhausted, nil)
		}
	}
	version := document.Version
	digest := sha256.Sum256(document.Content)
	v.preconditions[uri] = Precondition{URI: uri, Exists: true, SHA256: hex.EncodeToString(digest[:]), Version: &version}
	return document.Content, nil
}
