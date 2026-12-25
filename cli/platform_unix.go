//go:build !windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"golang.org/x/term"
)

func lockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
}

func detachProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func replaceExecutable(fresh, installed string) error {
	return os.Rename(fresh, installed)
}

func cleanupOldExecutable(string) {}

func terminalID() (string, error) {
	var window syscall.Stat_t
	if err := syscall.Fstat(int(os.Stdin.Fd()), &window); err != nil {
		return "", err
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d", host, window.Rdev))
	return "cli-" + hex.EncodeToString(sum[:4]), nil
}

func enableTerminalANSI() {}

func prepareTerminal() func() { return func() {} }

func watchResize(ctx context.Context, onResize func(cols, rows int)) {
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	resized <- syscall.SIGWINCH
	go func() {
		defer signal.Stop(resized)
		for {
			select {
			case <-ctx.Done():
				return
			case <-resized:
				columns, rows, err := term.GetSize(int(os.Stdout.Fd()))
				if err != nil {
					continue
				}
				onResize(columns, rows)
			}
		}
	}()
}

func sshControlOptions() ([]string, func(), error) {
	// macOS limits a socket path to 104 bytes, and its TMPDIR takes 49 of them.
	control, err := os.MkdirTemp("/tmp", "deployyy-")
	if err != nil {
		return nil, func() {}, err
	}
	options := []string{"-o", "ControlMaster=auto", "-o", "ControlPath=" + filepath.Join(control, "%C"), "-o", "ControlPersist=60"}
	return options, func() { os.RemoveAll(control) }, nil
}
