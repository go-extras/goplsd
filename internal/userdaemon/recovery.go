package userdaemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
)

const journalName = "activation.json"

type activation struct {
	Before installation `json:"before"`
	After  installation `json:"after"`
}

func (m *Manager) writeJournal(journal activation) error {
	if err := m.noPendingActivation(); err != nil {
		return err
	}
	data, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	return atomicPrivate(filepath.Join(m.options.InstallDir, journalName), data)
}

func (m *Manager) readJournal() (activation, error) {
	var journal activation
	data, err := readPrivate(filepath.Join(m.options.InstallDir, journalName), maxState)
	if err != nil {
		return journal, err
	}
	var encoded struct {
		Before json.RawMessage `json:"before"`
		After  json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal(data, &encoded); err != nil {
		return journal, err
	}
	journal.Before, err = m.decodeState(encoded.Before)
	if err != nil {
		return journal, err
	}
	journal.After, err = m.decodeState(encoded.After)
	if err != nil {
		return journal, err
	}
	if journal.Before.ConfigDir != journal.After.ConfigDir || journal.Before.RuntimeDir != journal.After.RuntimeDir || journal.Before.ServiceDir != journal.After.ServiceDir || journal.Before.Label != journal.After.Label {
		return journal, errors.New("activation journal changes installation ownership boundaries")
	}
	return journal, nil
}

func (m *Manager) noPendingActivation() error {
	_, err := m.readJournal()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("an interrupted activation is retained; run daemon rollback with this install directory")
}

func (m *Manager) clearJournal() error {
	// #nosec G703 -- Removes only the bounded, owner-validated activation journal
	// under the installation lock after successful activation or recovery.
	err := os.Remove(filepath.Join(m.options.InstallDir, journalName))
	if err != nil {
		return err
	}
	return syncParent(m.options.InstallDir)
}

func (m *Manager) recoverActivation(ctx context.Context, journal activation) error {
	current, err := m.load()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, journal.Before) && !reflect.DeepEqual(current, journal.After) {
		return errors.New("installation state changed outside the interrupted activation; retained for explicit recovery")
	}
	if err := m.verifySnapshot(ctx, journal.Before.Active); err != nil {
		return err
	}
	if err := m.stopKnown(ctx, journal.After, &journal.Before); err != nil {
		return err
	}
	if err := m.writeDefinition(journal.Before); err != nil {
		return err
	}
	if err := m.save(journal.Before); err != nil {
		return err
	}
	if err := m.register(ctx, journal.Before, true); err != nil {
		return err
	}
	if err := m.start(ctx, journal.Before); err != nil {
		return err
	}
	return m.clearJournal()
}
