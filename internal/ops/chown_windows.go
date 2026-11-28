//go:build windows

package ops

import (
	"context"
	"errors"
	"io"

	"github.com/neoautomata/restic-ops/internal/config"
)

// ChownRecursive returns an error on Windows because POSIX UID and GID ownership does not apply.
func ChownRecursive(_ context.Context, cfg config.ChownConfig, _ io.Writer) error {
	if !cfg.Enabled {
		return nil
	}
	return errors.New("recursive chown is not supported on Windows")
}
