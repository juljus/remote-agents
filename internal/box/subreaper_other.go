//go:build !linux

package box

import (
	"errors"
	"os"
	"syscall"
)

// The box side runs on Linux; other systems only build it for tests.
func becomeSubreaper() error { return errors.New("child subreapers need Linux") }

func helperProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

func setPipeSize(*os.File, int) error { return errors.New("sizing pipes needs Linux") }
