package userdaemon

import (
	"errors"
	"os"
	"path/filepath"
)

// The stop latch closes the gap between a queued OS job and acquisition of its
// lifetime lock. Stop persists it before testing locks. A late-starting job
// takes run.lock and reads this latch before loading state or spawning children.
// Only an explicit serialized Start/activation clears it.
const stopName = "stopped"

func (m *Manager) stopRequested() (bool, error) {
	data, err := readPrivate(filepath.Join(m.options.InstallDir, stopName), 256)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(data) != m.label() {
		return false, errors.New("stop latch belongs to another installation")
	}
	return true, nil
}

func (m *Manager) requestStop() error {
	if _, err := m.stopRequested(); err != nil {
		return err
	}
	return atomicPrivate(filepath.Join(m.options.InstallDir, stopName), []byte(m.label()))
}

func (m *Manager) allowStart() error {
	stopped, err := m.stopRequested()
	if err != nil {
		return err
	}
	if !stopped {
		return nil
	}
	// #nosec G703 -- Removes only the owner-validated stop latch for this exact
	// installation while the controller holds its interprocess operation lock.
	return os.Remove(filepath.Join(m.options.InstallDir, stopName))
}
