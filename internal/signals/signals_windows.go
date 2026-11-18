//go:build windows

package signals

import (
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

var (
	kernel32ProcSetConsoleCtrlHandler = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")
)

func setConsoleCtrlHandler(handler uintptr, add bool) error {
	var addVal uintptr
	if add {
		addVal = 1
	}
	r, _, err := kernel32ProcSetConsoleCtrlHandler.Call(handler, addVal)
	if r == 0 {
		return err
	}
	return nil
}

func initPlatform(c *Coordinator) func() {
	stopCh := make(chan struct{})

	if !c.customSigChan {
		signal.Notify(c.sigChan, os.Interrupt)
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

// RegisterConsoleCtrlHandler installs a Windows console control handler that routes
// CTRL_C_EVENT, CTRL_BREAK_EVENT, and CTRL_CLOSE_EVENT directly into the Coordinator.
// This is critical when raw console mode is enabled and standard Go signals may be bypassed.
func RegisterConsoleCtrlHandler(c *Coordinator) (func(), error) {
	if c == nil {
		return func() {}, nil
	}

	cb := windows.NewCallback(func(ctrlType uint32) uintptr {
		switch ctrlType {
		case windows.CTRL_C_EVENT, windows.CTRL_BREAK_EVENT:
			c.Trigger(os.Interrupt)
			return 1 // handled: suppress abrupt OS termination
		case windows.CTRL_CLOSE_EVENT, windows.CTRL_LOGOFF_EVENT, windows.CTRL_SHUTDOWN_EVENT:
			c.Trigger(syscall.SIGTERM)
			return 1
		default:
			return 0
		}
	})

	if err := setConsoleCtrlHandler(cb, true); err != nil {
		return nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = setConsoleCtrlHandler(cb, false)
		})
	}
	return cleanup, nil
}
