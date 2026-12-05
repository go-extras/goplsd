package editguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// Document is an explicitly supplied editor snapshot belonging to OriginClient.
// Disk-only keepers pass no documents. Supplying an editor snapshot never causes
// an overlay to be silently replaced with disk contents.
type Document struct {
	// URI is the exact didOpen protocol identity when an editor owns this
	// snapshot. The containing map may use the canonical physical file URI.
	URI     string
	Version int32
	Content []byte
}

type position struct {
	Line      *uint32 `json:"line"`
	Character *uint32 `json:"character"`
}
type textRange struct {
	Start *position `json:"start"`
	End   *position `json:"end"`
}
type textEdit struct {
	Range        *textRange `json:"range"`
	NewText      *string    `json:"newText"`
	AnnotationID string     `json:"annotationId,omitempty"`
}
type annotation struct {
	Label             string `json:"label"`
	NeedsConfirmation bool   `json:"needsConfirmation,omitempty"`
	Description       string `json:"description,omitempty"`
}
type workspaceEdit struct {
	Changes           map[string][]textEdit `json:"changes,omitempty"`
	DocumentChanges   []json.RawMessage     `json:"documentChanges,omitempty"`
	ChangeAnnotations map[string]annotation `json:"changeAnnotations,omitempty"`
}
type documentEdit struct {
	TextDocument struct {
		URI     string `json:"uri"`
		Version *int32 `json:"version"`
	} `json:"textDocument"`
	Edits []textEdit `json:"edits"`
}
type resourceOptions struct {
	Overwrite         bool `json:"overwrite,omitempty"`
	IgnoreIfExists    bool `json:"ignoreIfExists,omitempty"`
	Recursive         bool `json:"recursive,omitempty"`
	IgnoreIfNotExists bool `json:"ignoreIfNotExists,omitempty"`
}
type resourceOperation struct {
	Kind         string          `json:"kind"`
	URI          string          `json:"uri,omitempty"`
	OldURI       string          `json:"oldUri,omitempty"`
	NewURI       string          `json:"newUri,omitempty"`
	Options      resourceOptions `json:"options,omitzero"`
	AnnotationID string          `json:"annotationId,omitempty"`
}

// ValidateWorkspaceEdit is the explicit structured LSP proposal capability.
// It validates the complete operation before returning any preconditions, and
// never writes, renames, creates, or deletes a file. Ordered operations that
// reuse a destination require a virtual filesystem and are rejected explicitly.
func ValidateWorkspaceEdit(ctx context.Context, policy Policy, raw json.RawMessage, documents map[string]Document) (*Proposal, error) {
	v, err := newValidator(policy)
	if err != nil {
		return nil, err
	}
	if len(raw) > policy.MaxBytes {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	if err := uniqueKeys(raw); err != nil {
		return nil, v.failure(contract.CodeInvalidConfiguration, err)
	}
	var edit workspaceEdit
	if err := decode(raw, &edit); err != nil {
		return nil, v.failure(contract.CodeInvalidConfiguration, err)
	}
	used := make(map[string]bool)
	validateText := func(uri string, version *int32, edits []textEdit) error {
		path, err := v.uri(uri, true)
		if err != nil {
			return err
		}
		if used[path] {
			return v.failure(contract.CodeConflict, nil)
		}
		used[path] = true
		if len(used) > policy.MaxFiles {
			return v.failure(contract.CodeResourceExhausted, nil)
		}
		var content []byte
		document, open := documents[uri]
		if !open {
			document, open = documents[watch.PathURI(path)]
		}
		// gopls sends version 0, not null, for a file it read from disk. The
		// disk content then gets the same digest precondition as a null version.
		if version != nil && *version == 0 && !open {
			version = nil
		}
		if version != nil {
			if !open || document.Version != *version {
				return v.failure(contract.CodeConflict, nil)
			}
			if len(document.Content) > policy.MaxBytes {
				return v.failure(contract.CodeResourceExhausted, nil)
			}
			content = document.Content
			digest := sha256.Sum256(content)
			copyVersion := *version
			canonicalURI := watch.PathURI(path)
			v.preconditions[canonicalURI] = Precondition{URI: canonicalURI, Exists: true, SHA256: hex.EncodeToString(digest[:]), Version: &copyVersion}
		} else {
			if open {
				return v.failure(contract.CodeConflict, nil)
			}
			content, err = v.disk(ctx, path, false)
			if err != nil {
				return err
			}
		}
		return v.textEdits(content, edits, edit.ChangeAnnotations)
	}
	for uri, edits := range edit.Changes {
		if err := validateText(uri, nil, edits); err != nil {
			return nil, err
		}
	}
	for _, rawChange := range edit.DocumentChanges {
		var discriminator struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(rawChange, &discriminator); err != nil {
			return nil, v.failure(contract.CodeInvalidConfiguration, err)
		}
		if discriminator.Kind == "" {
			var document documentEdit
			if err := decode(rawChange, &document); err != nil {
				return nil, v.failure(contract.CodeInvalidConfiguration, err)
			}
			if err := validateText(document.TextDocument.URI, document.TextDocument.Version, document.Edits); err != nil {
				return nil, err
			}
			continue
		}
		var operation resourceOperation
		if err := decode(rawChange, &operation); err != nil {
			return nil, v.failure(contract.CodeInvalidConfiguration, err)
		}
		if operation.AnnotationID != "" {
			if _, exists := edit.ChangeAnnotations[operation.AnnotationID]; !exists {
				return nil, v.failure(contract.CodeInvalidConfiguration, nil)
			}
		}
		paths := []string{operation.URI}
		missing := []bool{false}
		switch operation.Kind {
		case "create":
			if operation.OldURI != "" || operation.NewURI != "" || operation.Options.Recursive || operation.Options.IgnoreIfNotExists {
				return nil, v.failure(contract.CodeInvalidConfiguration, nil)
			}
			missing[0] = true
		case "delete":
			if operation.OldURI != "" || operation.NewURI != "" || operation.Options.Overwrite || operation.Options.IgnoreIfExists {
				return nil, v.failure(contract.CodeInvalidConfiguration, nil)
			}
			missing[0] = operation.Options.IgnoreIfNotExists
		case "rename":
			if operation.URI != "" || operation.Options.Recursive || operation.Options.IgnoreIfNotExists {
				return nil, v.failure(contract.CodeInvalidConfiguration, nil)
			}
			paths = []string{operation.OldURI, operation.NewURI}
			missing = []bool{false, true}
		default:
			return nil, v.failure(contract.CodeUnsupportedBackend, nil)
		}
		for i, uri := range paths {
			path, err := v.resourceTarget(uri)
			if err != nil {
				return nil, err
			}
			if used[path] {
				return nil, v.failure(contract.CodeConflict, nil)
			}
			used[path] = true
			if _, err := v.diskFile(ctx, path, missing[i], true); err != nil {
				return nil, err
			}
			precondition := v.preconditions[watch.PathURI(path)]
			if precondition.Exists && (operation.Kind == "create" || operation.Kind == "rename" && i == 1) && !operation.Options.Overwrite && !operation.Options.IgnoreIfExists {
				return nil, v.failure(contract.CodeConflict, nil)
			}
		}
	}
	return v.proposal(), nil
}

func (v *validator) textEdits(content []byte, edits []textEdit, annotations map[string]annotation) error {
	if len(edits) > v.policy.MaxFiles {
		return v.failure(contract.CodeResourceExhausted, nil)
	}
	type interval struct{ start, end int }
	intervals := make([]interval, 0, len(edits))
	replacements := make(map[int]bool)
	for _, edit := range edits {
		if edit.Range == nil || edit.NewText == nil {
			return v.failure(contract.CodeInvalidConfiguration, nil)
		}
		if edit.AnnotationID != "" {
			if _, exists := annotations[edit.AnnotationID]; !exists {
				return v.failure(contract.CodeInvalidConfiguration, nil)
			}
		}
		start, ok := offset(content, edit.Range.Start)
		if !ok {
			return v.failure(contract.CodeInvalidConfiguration, nil)
		}
		end, ok := offset(content, edit.Range.End)
		if !ok || end < start {
			return v.failure(contract.CodeInvalidConfiguration, nil)
		}
		if start == end && replacements[start] {
			return v.failure(contract.CodeInvalidConfiguration, nil)
		}
		if end > start {
			replacements[start] = true
		}
		intervals = append(intervals, interval{start, end})
	}
	slices.SortStableFunc(intervals, func(a, b interval) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	for i := 1; i < len(intervals); i++ {
		if intervals[i].start < intervals[i-1].end {
			return v.failure(contract.CodeInvalidConfiguration, nil)
		}
	}
	return nil
}

func offset(content []byte, position *position) (int, bool) {
	if position == nil || position.Line == nil || position.Character == nil {
		return 0, false
	}
	start := 0
	for line := uint32(0); line < *position.Line; line++ {
		index := bytes.IndexByte(content[start:], '\n')
		if index < 0 {
			return 0, false
		}
		start += index + 1
	}
	units := uint32(0)
	for start < len(content) && content[start] != '\n' && content[start] != '\r' {
		if units == *position.Character {
			return start, true
		}
		r, size := utf8.DecodeRune(content[start:])
		if r == utf8.RuneError && size == 1 {
			return 0, false
		}
		units++
		if r > 0xffff {
			units++
		}
		if units > *position.Character {
			return 0, false
		}
		start += size
	}
	return start, units == *position.Character
}

func decode(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
	}
	return nil
}

func uniqueKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var visit func(int) error
	visit = func(depth int) error {
		if depth > 64 {
			return contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, compound := token.(json.Delim)
		if !compound {
			return nil
		}
		keys := make(map[string]bool)
		for decoder.More() {
			if delimiter == '{' {
				token, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := token.(string)
				if !ok || keys[key] {
					return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
				}
				keys[key] = true
			}
			if err := visit(depth + 1); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	if err := visit(0); err != nil {
		return err
	}
	if trailing := strings.TrimSpace(string(raw[decoder.InputOffset():])); trailing != "" {
		return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	return nil
}
