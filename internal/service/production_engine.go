package service

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/engine"
)

// RunEmbedded serves with the in-process gopls core instead of backend
// processes. It needs no backend executable or manifest. Each session runs
// the go command on the PATH of its profile's environment. The configured
// Go launcher's directory also goes first on the process PATH, for go
// commands that the core runs without a session environment.
func RunEmbedded(ctx context.Context, config Config, sharing bool) (err error) {
	if !filepath.IsAbs(config.Go) {
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	if err := os.Setenv("PATH", filepath.Dir(config.Go)+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return failure(contract.CodeInvalidConfiguration, err)
	}
	if sharing {
		restore := limitSharedParallelism()
		defer restore()
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
			restoreGC := TuneServiceGC()
			defer restoreGC()
		}
	}
	logWriter := engineLog(config.Logger)
	defer func() { err = errors.Join(err, logWriter.Close()) }()
	// Epochs only need to differ from those of earlier runs; the factory
	// increments its own on each restart.
	factory, err := engine.NewFactory(engine.Options{Log: logWriter, Sharing: sharing}, config.RuntimeDir, uint64(time.Now().UnixNano())|1)
	if err != nil {
		return err
	}
	config.BackendIdentity = factory.Identity()
	persister, closeStore, unavailable, openErr := configuredPersister(ctx, config)
	if openErr != nil {
		return openErr
	}
	config.artifactStoreUnavailable = unavailable
	if persister != nil {
		defer func() { err = errors.Join(err, closeStore()) }()
		config.persister = persister
	}
	s, err := New(config, factory)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = errors.Join(err, s.Close(closeCtx))
	}()
	s.editors, err = editor.New(factory, config.Limits, s.config.Logger)
	if err != nil {
		return err
	}
	s.editors.OnReady(s.manager.RecordAnalysis)
	s.backendStatus = factory.Status
	s.backendIdentity = factory.Identity
	s.embedded = true
	return s.Serve(ctx)
}

// engineLog sends each line of the core's own log to logger at debug level.
func engineLog(logger *slog.Logger) io.WriteCloser {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	reader, writer := io.Pipe()
	go func() {
		lines := bufio.NewScanner(reader)
		lines.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for lines.Scan() {
			logger.Debug("engine", "line", lines.Text())
		}
		// Keep draining after an overlong line so the core never blocks.
		if _, err := io.Copy(io.Discard, reader); err != nil {
			logger.Debug("engine log ended", "error", err)
		}
	}()
	return writer
}
