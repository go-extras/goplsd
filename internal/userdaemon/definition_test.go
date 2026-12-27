package userdaemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// macOS remembers its answer about file access for the program that launchd
// starts. Only the first version that can be the launcher changes it.
func TestUpdatesKeepTheLauncher(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("only launchd starts a launcher")
	}
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context()) // by a version without a launcher
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	m.ownDigest = func(ctx context.Context) (string, error) { return digestFile(ctx, m.options.Executable) }
	started := func() (launcher, active string) {
		state, err := m.load()
		c.Assert(err, qt.IsNil)
		c.Assert(m.checkDefinition(state), qt.IsNil)
		loaded, err := m.loaded(t.Context(), state)
		c.Assert(err, qt.IsNil)
		c.Assert(loaded, qt.IsTrue)
		arguments := strings.Split(strings.TrimSuffix(strings.TrimPrefix(f.job, "arguments = {\n\t\t"), "\n\t}\n"), "\n\t\t")
		active = m.binary(state.Active, "goplsd")
		run := []string{active, "daemon", "run", "--install-dir", m.options.InstallDir}
		if arguments[0] == active && arguments[2] == "run" {
			c.Assert(arguments, qt.DeepEquals, run)
			return "", active
		}
		c.Assert(arguments, qt.DeepEquals, append([]string{arguments[0], "daemon", "launch"}, run...))
		return arguments[0], active
	}
	launcher, first := started()
	c.Assert(launcher, qt.Equals, "")
	update := func(content string) (launcher, active string) {
		c.Assert(os.WriteFile(m.options.Executable, []byte(content), 0o600), qt.IsNil)
		_, err := m.Update(t.Context())
		c.Assert(err, qt.IsNil)
		return started()
	}
	launcher, second := update("daemon-two")
	c.Assert(launcher, qt.Equals, second)
	launcher, third := update("daemon-three")
	c.Assert(launcher, qt.Equals, second)
	c.Assert(third, qt.Not(qt.Equals), second)

	// The job of the third version does not pass for one of the second.
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	other := state
	other.Active = *state.Previous
	_, err = m.loaded(t.Context(), other)
	c.Assert(err, qt.ErrorMatches, "launchd label belongs to another executable")

	_, err = m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	launcher, active := started()
	c.Assert([]string{launcher, active}, qt.DeepEquals, []string{second, second})
	_, err = m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)

	// A changed launcher fails before the running service stops.
	c.Assert(os.WriteFile(second, []byte("changed"), 0o600), qt.IsNil)
	starts := f.starts
	status, err := m.Status(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(status.Recovery, qt.Contains, "digest mismatch")
	c.Assert(os.WriteFile(m.options.Executable, []byte("daemon-four"), 0o600), qt.IsNil)
	_, err = m.Update(t.Context())
	c.Assert(err, qt.ErrorMatches, ".*digest mismatch.*")
	c.Assert(f.running, qt.IsTrue)
	c.Assert(f.starts, qt.Equals, starts)
	c.Assert(first, qt.Not(qt.Equals), second)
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

// launchd removes a job some time after launchctl bootout has returned.
func TestUpdateWaitsUntilLaunchdHasRemovedTheJob(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only launchd lists a job after its end")
	}
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	m.ownDigest = func(ctx context.Context) (string, error) { return digestFile(ctx, m.options.Executable) }
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	for _, content := range []string{"daemon-two", "daemon-three"} {
		c.Assert(os.WriteFile(m.options.Executable, []byte(content), 0o600), qt.IsNil)
		f.lingers = 3
		status, err := m.Update(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(f.lingers, qt.Equals, 0)
		c.Assert(status.Loaded, qt.IsTrue)
		c.Assert(status.Ready, qt.IsTrue)
	}
}
