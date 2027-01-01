package script

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
)

// memoryOf gives the bytes of a process that are in memory, or 0 if it is gone.
func memoryOf(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0
	}
	fields := bytes.Fields(data)
	if len(fields) < 3 {
		return 0
	}
	resident, _ := strconv.ParseInt(string(fields[1]), 10, 64)
	shared, _ := strconv.ParseInt(string(fields[2]), 10, 64) // the executable itself
	return (resident - shared) * int64(os.Getpagesize())
}
