package live

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// PIDAlive reports whether pid is a running process. A zombie is not alive:
// the server has exited and is only waiting to be reaped. pid 0 is not a process.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	return !zombie(pid)
}

// zombie reads /proc/pid/stat. The state character sits after the comm field,
// which is wrapped in parentheses and may itself contain parentheses.
func zombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	text := string(data)
	end := strings.LastIndex(text, ")")
	if end < 0 || end+2 >= len(text) {
		return false
	}
	rest := strings.TrimSpace(text[end+1:])
	return rest != "" && rest[0] == 'Z'
}
