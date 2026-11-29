package editor

import (
	"bytes"
	"encoding/json"
	"errors"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// Windows gopls expects long, OS-spelled paths in workspace and document
// URIs. Preserve each client's spelling at the downstream boundary even when
// the native session uses the equivalent long path.
func (s *session) upstreamFrame(raw []byte) ([]byte, error) {
	if runtime.GOOS != "windows" {
		return raw, nil
	}
	return mapLSPURIs(raw, func(uri string) string {
		path, err := watch.URIPath(uri)
		if err != nil {
			return uri
		}
		canonical, err := project.CanonicalPath(path)
		if err != nil {
			return uri
		}
		longURI := watch.PathURI(canonical)
		if longURI == uri {
			return uri
		}
		s.mu.Lock()
		if s.clientURIs == nil {
			s.clientURIs = make(map[string]string)
		}
		if len(s.clientURIs) < min(s.registry.limits.MaxFiles, 4096) {
			s.clientURIs[longURI] = uri
		}
		s.mu.Unlock()
		return longURI
	})
}

func (s *session) downstreamFrame(raw []byte) ([]byte, error) {
	if runtime.GOOS != "windows" {
		return raw, nil
	}
	return mapLSPURIs(raw, func(uri string) string {
		path, err := watch.URIPath(uri)
		if err != nil {
			return uri
		}
		s.mu.Lock()
		key := watch.PathURI(path)
		exact := s.documents[key].URI
		if exact == "" {
			exact = s.clientURIs[key]
		}
		s.mu.Unlock()
		if exact != "" {
			return exact
		}
		return watch.PathURI(s.editorPath(path))
	})
}

func mapLSPURIs(raw []byte, route func(string) string) ([]byte, error) {
	var message any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&message); err != nil {
		return nil, err
	}
	changed := false
	var visit func(any, int) error
	visit = func(value any, depth int) error {
		if depth > 128 {
			return errors.New("LSP URI mapping depth exceeds limit")
		}
		switch node := value.(type) {
		case []any:
			for _, item := range node {
				if err := visit(item, depth+1); err != nil {
					return err
				}
			}
		case map[string]any:
			for key, item := range node {
				switch key {
				case "uri", "rootUri", "scopeUri", "oldUri", "newUri", "targetUri", "documentUri":
					if uri, ok := item.(string); ok {
						mapped := route(uri)
						changed = changed || mapped != uri
						node[key] = mapped
					}
				case "changes":
					if edits, ok := item.(map[string]any); ok {
						mapped := make(map[string]any, len(edits))
						for uri, edits := range edits {
							key := uri
							if strings.HasPrefix(uri, "file://") {
								key = route(uri)
							}
							if _, exists := mapped[key]; exists {
								return errors.New("LSP edit contains duplicate URI aliases")
							}
							changed = changed || key != uri
							mapped[key] = edits
						}
						node[key] = mapped
					} else if err := visit(item, depth+1); err != nil {
						return err
					}
				case "data", "initializationOptions", "settings":
					// LSP extension payloads are opaque to the relay.
				default:
					if err := visit(item, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := visit(message, 0); err != nil {
		return nil, err
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(message)
}
