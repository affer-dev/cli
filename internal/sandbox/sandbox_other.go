//go:build !linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
)

func defaultProbeLandlock() (int, error) {
	return 0, errors.New("Landlock is only supported on Linux")
}

// RunLandlockHelperFromEnv is only valid on Linux.
func RunLandlockHelperFromEnv() int {
	fmt.Fprintln(os.Stderr, "sandbox: Landlock helper unsupported on non-Linux platform")
	return 126
}
