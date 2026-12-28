//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package log

import (
	"errors"
	"os"
)

// Without a lock that ends with its process the file store cannot hold what it promises, so it does not open.
func tryLock(*os.File) (bool, error) { return false, errors.ErrUnsupported }

func unlockFile(*os.File) {}
