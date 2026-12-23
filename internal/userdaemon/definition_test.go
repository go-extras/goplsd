package userdaemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"
)

// normalPriority is what a service manager needs to run the service like an
// ordinary program. systemd does so by default.
var normalPriority = map[string]string{
	"darwin":  "<key>ProcessType</key><string>Interactive</string>",
	"windows": "<Priority>5</Priority>",
}[runtime.GOOS]

func definitionText(c *qt.C, m *Manager, state installation) string {
	c.Helper()
	data, err := readPrivate(definitionPath(state), maxState)
	c.Assert(err, qt.IsNil)
	return string(decodeTaskOutput(data))
}

// An installation from before the priority setting gets it with an update. A
// rollback returns the old definition, because the old daemon compares the
// file with the only form it knows and refuses to start under another one.
func TestDefinitionFollowsTheInstalledVersion(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	old, err := m.load()
	c.Assert(err, qt.IsNil)
	before := definitionText(c, m, old)

	c.Assert(os.WriteFile(m.options.Executable, []byte("daemon-two"), 0o600), qt.IsNil)
	m.ownDigest = func(ctx context.Context) (string, error) { return digestFile(ctx, m.options.Executable) }
	updated, err := m.Update(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(updated.Ready, qt.IsTrue)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(m.checkDefinition(state), qt.IsNil)
	if normalPriority != "" {
		c.Assert(before, qt.Not(qt.Contains), normalPriority)
		c.Assert(definitionText(c, m, state), qt.Contains, normalPriority)
	}

	_, err = m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	state, err = m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(state.Active, qt.Equals, old.Active)
	c.Assert(definitionText(c, m, state), qt.Equals, before)

	_, err = m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	state, err = m.load()
	c.Assert(err, qt.IsNil)
	if normalPriority != "" {
		c.Assert(definitionText(c, m, state), qt.Contains, normalPriority)
	}
}

// A changed or damaged record must not make a foreign definition look owned.
func TestDefinitionRevisionRecord(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	m := newFixtureManager(t).manager
	m.ownDigest = func(ctx context.Context) (string, error) { return digestFile(ctx, m.options.Executable) }
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	record := filepath.Join(m.options.InstallDir, "versions", state.Active.ID, definitionRevisionName)
	c.Assert(m.definitionRevision(state.Active), qt.Equals, definitionRevision)
	for _, content := range []string{"", "two", "1"} {
		c.Assert(os.WriteFile(record, []byte(content), 0o600), qt.IsNil)
		c.Assert(m.definitionRevision(state.Active), qt.Equals, 1)
		if normalPriority != "" {
			c.Assert(m.checkDefinition(state), qt.ErrorMatches, "service definition differs.*")
		}
	}
	c.Assert(os.Remove(record), qt.IsNil)
	c.Assert(m.definitionRevision(state.Active), qt.Equals, 1)
}

// Some systems let a user run a program that they may not read. The update
// itself does not need to read it.
func TestUnreadableProgramLeavesTheRevisionOut(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		err  error
		want string
	}{
		{name: "permission", err: &os.PathError{Op: "open", Path: "goplsd", Err: os.ErrPermission}},
		{name: "other", err: errors.New("disk failure"), want: ".*disk failure.*"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			m := newFixtureManager(t).manager
			m.ownDigest = func(context.Context) (string, error) { return "", row.err }
			_, err := m.Install(t.Context())
			if row.want != "" {
				c.Assert(err, qt.ErrorMatches, row.want)
				return
			}
			c.Assert(err, qt.IsNil)
			state, err := m.load()
			c.Assert(err, qt.IsNil)
			_, err = os.Stat(filepath.Join(m.options.InstallDir, "versions", state.Active.ID, definitionRevisionName))
			c.Assert(err, qt.ErrorIs, os.ErrNotExist)
		})
	}
}
