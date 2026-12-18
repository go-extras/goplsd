package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/supervisor"
)

// failureLogLimit bounds the retained service log of one test.
const failureLogLimit = 256 << 10

// failureLog keeps the newest service log records of a test and reports them
// only if the test fails, so a native failure shows the service's own account
// of it (#182) without adding output to passing runs.
type failureLog struct {
	mu        sync.Mutex
	data      []byte
	discarded int
}

func (l *failureLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.data = append(l.data, p...)
	if excess := len(l.data) - failureLogLimit; excess > 0 {
		l.discarded += excess
		l.data = append(l.data[:0], l.data[excess:]...)
	}
	return len(p), nil
}

func newFailureLogger(t *testing.T) *slog.Logger {
	t.Helper()
	log := &failureLog{}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		log.mu.Lock()
		defer log.mu.Unlock()
		t.Logf("service log (%d earlier bytes discarded):\n%s", log.discarded, log.data)
	})
	return slog.New(slog.NewJSONHandler(log, nil))
}

// loggedEditorBackend adds the private cause of a refused editor to the
// failure log. The service's own record has only the public code, which does
// not tell a failed Go command from a changed tool file.
type loggedEditorBackend struct {
	editor.Backend
	logger *slog.Logger
}

func (b loggedEditorBackend) OpenEditor(ctx context.Context, spec supervisor.SessionSpec) (editor.Upstream, error) {
	upstream, err := b.Backend.OpenEditor(ctx, spec)
	if err != nil {
		cause := err
		if typed, ok := errors.AsType[*contract.Error](err); ok && typed.Unwrap() != nil {
			cause = typed.Unwrap()
		}
		b.logger.Info("editor_open_failed", "error", err, "cause", cause)
	}
	return upstream, err
}
