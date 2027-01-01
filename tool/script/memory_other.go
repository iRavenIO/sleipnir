//go:build !linux

package script

// memoryOf gives nothing here. The child looks at its own memory on every system.
func memoryOf(int) int64 { return 0 }
