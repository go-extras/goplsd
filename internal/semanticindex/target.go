package semanticindex

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/golaunch"
)

// prepareTypeSizes runs under buildSlot before loading package metadata. The
// service supplies an explicit GOARCH from its verified profile. Standalone
// callers can use the SDK default, which is resolved once and kept for all
// subsequent package discovery and compiler export loads in this engine.
func (e *Engine) prepareTypeSizes(ctx context.Context, root string) error {
	if e.sizes != nil {
		return nil
	}
	var arch string
	for _, entry := range slices.Backward(e.environment) {
		key, value, ok := strings.Cut(entry, "=")
		if ok && (key == "GOARCH" || runtime.GOOS == "windows" && strings.EqualFold(key, "GOARCH")) {
			arch = value
			break
		}
	}
	implicit := arch == ""
	if implicit {
		// #nosec G204 -- The same caller-selected Go command is used for discovery.
		command := exec.CommandContext(ctx, e.goPath, "env", "GOARCH")
		command.Dir, command.Env, command.WaitDelay = root, e.environment, time.Second
		var stdout limitedOutput
		stdout.max = 256
		command.Stdout = &stdout
		if err := golaunch.Run(ctx, command); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("resolve index target architecture: %w", err)
		}
		arch = strings.TrimSpace(stdout.buffer.String())
	}
	sizes := types.SizesFor("gc", arch)
	if sizes == nil {
		return errors.New("unsupported Go type layout for the target architecture")
	}
	if implicit {
		e.environment = append(e.environment, "GOARCH="+arch)
	}
	e.sizes = sizes
	navigation := &dependencyNavigator{coldSlot: make(chan struct{}, 1), sizes: sizes, maxBytes: e.maxBytes}
	// Ownership can observe the engine while the first build holds buildSlot.
	e.mu.Lock()
	e.dependencyNavigation = navigation
	e.mu.Unlock()
	return nil
}
