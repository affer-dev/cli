package commands

import (
	"context"
	"os/exec"

	"github.com/affer-dev/affer/internal/procenv"
)

func shellExec(ctx context.Context, command, dir string) *exec.Cmd {
	prep, err := procenv.DefaultRunner().Prepare(ctx, procenv.Spec{
		Command: command,
		Dir:     dir,
	})
	if err != nil {
		c := exec.CommandContext(ctx, procenv.FindBash(), "-c", command)
		if dir != "" {
			c.Dir = dir
		}
		return c
	}
	return prep.Cmd
}
