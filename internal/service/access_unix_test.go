//go:build unix

package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// A pipe without a writer holds every reader in open, as macOS does until the
// user allows the access to a volume.
func TestBlockedCacheIsNamed(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := t.TempDir()
	blocked, own := filepath.Join(directory, "service-cache"), filepath.Join(directory, "own-cache")
	c.Assert(unix.Mkfifo(blocked, 0o600), qt.IsNil)
	c.Assert(os.Mkdir(own, 0o700), qt.IsNil)
	s, _ := testServiceConfigured(t, t.TempDir(), func(config *Config) {
		config.Environment = append(config.Environment, "GOMODCACHE="+blocked, "GOCACHE="+own)
	})
	add := func(profile project.Profile) string {
		root := t.TempDir()
		c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/access\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
		added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: root, Discovery: "none", DefaultProfile: "default", Profiles: map[string]project.Profile{"default": profile}}})
		c.Assert(added.Error, qt.IsNil)
		return root
	}
	root, separate := add(project.Profile{}), add(project.Profile{Env: map[string]string{"GOMODCACHE": own}})

	response := s.Control(t.Context(), Request{Version: 1, Operation: "access"})
	reason, _, ok := response.Error.BlockedAccess()
	c.Assert(ok, qt.IsTrue)
	c.Assert(reason, qt.Contains, blocked)
	response = s.Control(t.Context(), Request{Version: 1, Operation: "doctor", Selection: bridge.Selection{Root: root}})
	doctor, ok := response.Result.(Doctor)
	c.Assert(ok, qt.IsTrue)
	c.Assert(doctor.Healthy, qt.IsFalse)
	c.Assert(doctor.Error.Message, qt.Contains, blocked)
	c.Assert(s.Access(t.Context(), bridge.Selection{Root: separate}), qt.IsNil)

	for operation, named := range map[string]bool{"status": true, "support": false} {
		response = s.Control(t.Context(), Request{Version: 1, Operation: operation})
		c.Assert(response.Error, qt.IsNil)
		status, ok := response.Result.(Status)
		c.Assert(ok, qt.IsTrue)
		c.Assert(status.Access.Code, qt.Equals, contract.CodeNotReady)
		data, err := json.Marshal(status.Access)
		c.Assert(err, qt.IsNil)
		if named {
			c.Assert(string(data), qt.Contains, blocked)
		} else {
			c.Assert(string(data), qt.Not(qt.Contains), directory)
			c.Assert(string(data), qt.Contains, "Ask the user to")
		}
	}

	writer, err := os.OpenFile(blocked, os.O_WRONLY, 0) // #nosec G304 -- The pipe is in this test's temporary directory.
	c.Assert(err, qt.IsNil)
	c.Assert(writer.Close(), qt.IsNil)
}
