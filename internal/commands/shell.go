package commands

import (
	"context"

	"github.com/affer-dev/affer/internal/procenv"
)

func prepareShell(ctx context.Context, command, dir string) (*procenv.Prepared, error) {
	return procenv.DefaultRunner().Prepare(ctx, procenv.Spec{
		Command: command,
		Dir:     dir,
	})
}
