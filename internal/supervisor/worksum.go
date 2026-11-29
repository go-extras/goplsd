package supervisor

import (
	"context"

	"github.com/go-extras/goplsd/internal/gocommandguard"
)

func workspaceChecksumOverlay(ctx context.Context, runtimeDir string, environment []string) (string, func() error, error) {
	return gocommandguard.WorkspaceChecksumOverlay(ctx, runtimeDir, environment)
}
