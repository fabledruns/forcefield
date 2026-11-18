//go:build !linux && !darwin && !windows && !freebsd && !openbsd && !netbsd && !dragonfly && !solaris && !illumos

package task

import (
	"fmt"
	"runtime"
)

// atomicMoveNoReplacePlatform fails closed on unsupported operating systems.
func atomicMoveNoReplacePlatform(src, dst string) error {
	return fmt.Errorf("%w: atomic no-replace not supported on %s", ErrRollbackUnsupported, runtime.GOOS)
}

// sameFileIdentityPlatform fails closed on unsupported operating systems.
func sameFileIdentityPlatform(pathA, pathB string) (bool, error) {
	return false, fmt.Errorf("%w: file identity comparison not supported on %s", ErrRollbackUnsupported, runtime.GOOS)
}
