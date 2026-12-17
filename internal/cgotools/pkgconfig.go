// Package cgotools observes the inputs Go obtains through selected cgo tools.
package cgotools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	directoryKey = "GOPLSD_PKG_CONFIG_DIRECTORY"
	launcherKey  = "GOPLSD_PKG_CONFIG_LAUNCHER"
	originalKey  = "GOPLSD_PKG_CONFIG_ORIGINAL"
	maxRecord    = 64 << 10
	maxOutput    = 64 << 10
	probeTimeout = 10 * time.Second
)

// ConfigurePkgConfig routes Go's pkg-config calls through the adapter. An
// empty adapter selects the current executable.
// The caller owns directory and retains the original launcher's identity.
func ConfigurePkgConfig(environment []string, directory, launcher, adapter string) ([]string, error) {
	self, err := quotedExecutable(adapter)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		return nil, err
	}
	var original string
	for _, entry := range environment {
		if value, found := strings.CutPrefix(entry, "PKG_CONFIG="); found {
			original = value
		}
	}
	return append(slices.Clone(environment), directoryKey+"="+directory, launcherKey+"="+launcher,
		originalKey+"="+original, "PKG_CONFIG="+self), nil
}

func quotedExecutable(self string) (string, error) {
	if self == "" {
		var err error
		self, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	quote := "'"
	if strings.Contains(self, quote) {
		quote = `"`
		if strings.Contains(self, quote) {
			return "", errors.New("cgo tool adapter path cannot be quoted")
		}
	}
	return quote + self + quote, nil
}

type pkgConfigCall struct {
	Dir         string
	Args        []string
	Environment []string
	Result      [sha256.Size]byte
	Exit        int
}

func query(args []string) bool {
	return len(args) > 0 && (args[0] == "--cflags" || args[0] == "--libs")
}

// runPkgConfig handles a pkg-config query passed to the broker executable by
// Go. Record the observed bytes and status before returning them. Go supplies
// and validates the arguments. The recheck uses that exact invocation.
func runPkgConfig(ctx context.Context, args []string, stdout, stderr io.Writer) (int, bool) {
	directory := os.Getenv(directoryKey)
	if directory == "" || !query(args) {
		return 0, false
	}
	launcher := os.Getenv(launcherKey)
	if !filepath.IsAbs(directory) || !filepath.IsAbs(launcher) {
		return adapterFailure(stderr), true
	}
	dir, err := os.Getwd()
	if err != nil || markUsed(directory) != nil {
		return adapterFailure(stderr), true
	}
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == directoryKey || key == launcherKey || key == originalKey || strings.EqualFold(key, "PKG_CONFIG")
	})
	if original := os.Getenv(originalKey); original != "" {
		environment = append(environment, "PKG_CONFIG="+original)
	}
	call := pkgConfigCall{Dir: dir, Args: args, Environment: environment}
	output, exit, err := call.run(ctx, launcher)
	if err != nil {
		return adapterFailure(stderr), true
	}
	call.Result, call.Exit = sha256.Sum256(output), exit
	if err := pkgConfigJournal.record(directory, call); err != nil {
		return adapterFailure(stderr), true
	}
	if _, err := stdout.Write(output); err != nil {
		return adapterFailure(stderr), true
	}
	return exit, true
}

func adapterFailure(stderr io.Writer) int {
	//nolint:errcheck // This is a best-effort diagnostic for an already failed invocation.
	_, _ = io.WriteString(stderr, "goplsd could not verify the pkg-config invocation\n")
	return 1
}

func (i pkgConfigCall) run(ctx context.Context, launcher string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// #nosec G204 G702 -- The profile selects the tool. Go validates the observed arguments; no shell is used.
	command := exec.CommandContext(ctx, launcher, i.Args...)
	command.Dir, command.Env = i.Dir, i.Environment
	output := &limitedOutput{cancel: cancel, limit: maxOutput}
	command.Stdout, command.Stderr = output, output // Go reads combined output.
	command.WaitDelay = time.Second
	err := command.Run()
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) && exited.ExitCode() >= 0 {
		return output.buffer.Bytes(), exited.ExitCode(), nil
	}
	return output.buffer.Bytes(), 0, err
}

type limitedOutput struct {
	buffer bytes.Buffer
	cancel context.CancelFunc
	limit  int
}

func (o *limitedOutput) Write(data []byte) (int, error) {
	if len(data) > o.limit-o.buffer.Len() {
		o.cancel()
		return 0, errors.New("cgo tool output exceeds its limit")
	}
	return o.buffer.Write(data)
}

// PkgConfigCurrent rechecks the recorded calls and their effective results.
func PkgConfigCurrent(ctx context.Context, directory, launcher string) (bool, error) {
	return pkgConfigJournal.verify(ctx, directory, func(root *os.Root, names []string) (bool, error) {
		for _, name := range names {
			data, _, err := safefs.ReadFile(ctx, root, name, maxRecord)
			if err != nil {
				return false, err
			}
			var call pkgConfigCall
			if err := json.Unmarshal(data, &call); err != nil || name != recordName(data) || !query(call.Args) || !filepath.IsAbs(call.Dir) {
				return false, errors.New("invalid pkg-config observation")
			}
			output, code, err := call.run(ctx, launcher)
			if err != nil || code != call.Exit || sha256.Sum256(output) != call.Result {
				return false, err
			}
		}
		return true, nil
	})
}
