//go:build windows

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

var powerSupported = true

// powerAction is replaced in tests, so that they never touch the PC.
var powerAction = platformPower

func platformPower(action AfterAction) error {
	if action == AfterShutDown {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		// No /f: a program with unsaved work may still stop it.
		cmd := exec.Command(filepath.Join(root, "System32", "shutdown.exe"), "/s", "/t", "0")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return cmd.Run()
	}
	if err := allowPowerChanges(); err != nil {
		return err
	}
	// Sleep, not hibernate, without forcing, wake events on.
	ok, _, err := windows.NewLazySystemDLL("powrprof.dll").NewProc("SetSuspendState").Call(0, 0, 0)
	if ok&0xff == 0 {
		return fmt.Errorf("sleep was refused: %w", err)
	}
	return nil
}

func allowPowerChanges() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	name, err := windows.UTF16PtrFromString("SeShutdownPrivilege")
	if err != nil {
		return err
	}
	privileges := windows.Tokenprivileges{PrivilegeCount: 1}
	if err := windows.LookupPrivilegeValue(nil, name, &privileges.Privileges[0].Luid); err != nil {
		return err
	}
	privileges.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	return windows.AdjustTokenPrivileges(token, false, &privileges, 0, nil, nil)
}
