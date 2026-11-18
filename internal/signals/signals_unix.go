//go:build !windows

package signals

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

func initPlatform(c *Coordinator) func() {
	stopCh := make(chan struct{})

	if !c.customSigChan {
		signal.Notify(c.sigChan, os.Interrupt, syscall.SIGTERM)
	}

	go func() {
		for {
			select {
			case sig, ok := <-c.sigChan:
				if !ok {
					return
				}
				c.Trigger(sig)
			case <-stopCh:
				return
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			if !c.customSigChan {
				signal.Stop(c.sigChan)
			}
		})
	}
}

// RegisterConsoleCtrlHandler is a no-op on non-Windows platforms as POSIX signal
// handling is already installed by initPlatform.
func RegisterConsoleCtrlHandler(c *Coordinator) (func(), error) {
	return func() {}, nil
}
