//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

var procGetConsoleWindow = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow")

func lockFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped)
}

func detachProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
}

func replaceExecutable(fresh, installed string) error {
	// Windows refuses to overwrite a running executable, but allows renaming it in the same folder.
	old := installed + ".old"
	_ = os.Remove(old)
	if err := os.Rename(installed, old); err != nil {
		return err
	}
	if err := os.Rename(fresh, installed); err != nil {
		_ = os.Rename(old, installed)
		return err
	}
	_ = os.Remove(old)
	return nil
}

func cleanupOldExecutable(installed string) {
	_ = os.Remove(installed + ".old")
}

func terminalID() (string, error) {
	host, _ := os.Hostname()
	id := os.Getenv("WT_SESSION")
	if id == "" {
		if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd != 0 {
			id = fmt.Sprintf("hwnd-%x", hwnd)
		} else {
			id = fmt.Sprintf("ppid-%d", os.Getppid())
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %s", host, id))
	return "cli-" + hex.EncodeToString(sum[:4]), nil
}

func enableVT(file *os.File) func() {
	handle := windows.Handle(file.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return func() {}
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return func() {}
	}
	if err := windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return func() {}
	}
	return func() { _ = windows.SetConsoleMode(handle, mode) }
}

func enableTerminalANSI() {
	enableVT(os.Stdout)
	enableVT(os.Stderr)
}

func prepareTerminal() func() {
	restoreOut := enableVT(os.Stdout)
	restoreErr := enableVT(os.Stderr)
	return func() {
		restoreErr()
		restoreOut()
	}
}

func watchResize(ctx context.Context, onResize func(cols, rows int)) {
	send := func(lastCols, lastRows int) (int, int) {
		columns, rows, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil || (columns == lastCols && rows == lastRows) {
			return lastCols, lastRows
		}
		onResize(columns, rows)
		return columns, rows
	}
	cols, rows := send(0, 0)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cols, rows = send(cols, rows)
			}
		}
	}()
}

func sshControlOptions() ([]string, func(), error) {
	// OpenSSH on Windows has no ControlMaster support.
	return nil, func() {}, nil
}
