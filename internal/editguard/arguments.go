package editguard

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// ValidateArguments checks the same audited selectors as PrepareArguments.
// Native dispatch must use the prepared copy to preserve the keeper's canonical
// path spelling across macOS ancestor links and Windows short-name aliases.
func ValidateArguments(policy Policy, name string, arguments any) error {
	_, err := PrepareArguments(policy, name, arguments)
	return err
}

// PrepareArguments validates and canonicalizes only the pinned native tools'
// file, from_file, files, dir and location.uri selectors. Other fields retain their raw
// JSON values, and malformed native schemas remain for the native tool to reject.
func PrepareArguments(policy Policy, name string, arguments any) (json.RawMessage, error) {
	return prepareArguments(policy, name, arguments, func(path string) string { return path })
}

// PrepareEditorArguments validates the same physical scope as disk dispatch,
// then uses the path spelling owned by the verified native editor session.
func PrepareEditorArguments(policy Policy, name string, arguments any, editorPath func(string) string) (json.RawMessage, error) {
	return prepareArguments(policy, name, arguments, editorPath)
}

func prepareArguments(policy Policy, name string, arguments any, route func(string) string) (json.RawMessage, error) {
	if _, err := Classify(name); err != nil {
		return nil, err
	}
	v, err := newValidator(policy)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return nil, v.failure(contract.CodeInvalidConfiguration, err)
	}
	if len(data) > policy.MaxBytes {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(data, &args); err != nil || args == nil {
		return data, nil
	}
	fileTools := []string{"go_context", "go_file_context", "go_file_metadata", "go_file_diagnostics", "go_symbol_references", "go_rename_symbol", "go_call_hierarchy", "go_symbol_source"}
	// They read an empty path as an omitted one.
	optionalFile := []string{"go_call_hierarchy", "go_symbol_references", "go_symbol_source"}
	if slices.Contains(fileTools, name) {
		selectors := []string{"file"}
		if name == "go_call_hierarchy" {
			selectors = append(selectors, "from_file")
		}
		for _, selector := range selectors {
			var file *string
			if raw, exists := args[selector]; !exists || json.Unmarshal(raw, &file) != nil || file == nil || *file == "" && slices.Contains(optionalFile, name) {
				continue
			}
			resolved, err := v.argument(*file, name == "go_rename_symbol")
			if err != nil {
				return nil, err
			}
			args[selector], err = json.Marshal(route(resolved))
			if err != nil {
				return nil, err
			}
		}
	}
	if name == "go_diagnostics" {
		var files []*string
		if raw, exists := args["files"]; exists && string(raw) != "null" && json.Unmarshal(raw, &files) == nil {
			for _, file := range files {
				if file == nil {
					return data, nil
				}
			}
			if len(files) > policy.MaxFiles {
				return nil, v.failure(contract.CodeResourceExhausted, nil)
			}
			resolved := make([]string, len(files))
			for index, file := range files {
				resolved[index], err = v.argument(*file, false)
				if err != nil {
					return nil, err
				}
				resolved[index] = route(resolved[index])
			}
			args["files"], err = json.Marshal(resolved)
			if err != nil {
				return nil, err
			}
		}
	}
	if name == "go_workspace" {
		var directory string
		if raw, exists := args["dir"]; exists && json.Unmarshal(raw, &directory) == nil && directory != "" {
			uri := strings.HasPrefix(directory, "file://")
			if uri {
				directory, err = nativeURIPath(directory)
				if err != nil {
					return nil, err
				}
			}
			directory, err = v.argument(directory, false)
			if err != nil {
				return nil, err
			}
			directory = route(directory)
			if uri {
				directory = watch.PathURI(directory)
			}
			args["dir"], err = json.Marshal(directory)
			if err != nil {
				return nil, err
			}
		}
	}
	if name == "go_references" {
		var location map[string]json.RawMessage
		if raw, exists := args["location"]; exists && json.Unmarshal(raw, &location) == nil && location != nil {
			var uri string
			if raw, exists := location["uri"]; exists && json.Unmarshal(raw, &uri) == nil && uri != "" {
				path, err := nativeURIPath(uri)
				if err != nil {
					return nil, err
				}
				path, err = v.argument(path, false)
				if err != nil {
					return nil, err
				}
				location["uri"], err = json.Marshal(watch.PathURI(route(path)))
				if err != nil {
					return nil, err
				}
				args["location"], err = json.Marshal(location)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	prepared, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if len(prepared) > policy.MaxBytes {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	return prepared, nil
}

// argument also refuses a path that the inventory leaves out: an answer about it
// could be older than the file on disk.
func (v *validator) argument(path string, edit bool) (string, error) {
	path = watch.ArgumentPath(v.policy.Root, path)
	resolved, err := v.target(path, edit)
	if err != nil {
		return "", err
	}
	return resolved, v.listed(path, resolved)
}

// This compatibility spelling is confined to selectors that pinned gopls
// decodes with protocol.ParseDocumentURI. Watch and structured-edit URIs remain
// strict. The resulting local path always passes the ordinary scope checks.
func nativeURIPath(value string) (string, error) {
	if !strings.HasPrefix(value, "file://") {
		return "", contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if !strings.HasPrefix(value, "file:///") {
		value = "file:///" + value[len("file://"):]
	}
	path, err := url.PathUnescape(value[len("file://"):])
	if err != nil {
		return "", err
	}
	return watch.URIPath((&url.URL{Scheme: "file", Path: path}).String())
}
