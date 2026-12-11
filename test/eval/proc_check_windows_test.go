//go:build windows

package eval

func isProcessAlive(pid int) bool {
	return false
}

func forceKillProcess(pid int) {}
