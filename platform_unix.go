//go:build !windows

package main

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

// isTerminal reports whether f looks like an interactive console. /dev/null
// is also a character device, so it is excluded explicitly.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(fi, null) {
		return false
	}
	return true
}

// detach starts the child in its own session so it outlives the terminal.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func pauseIfOwnConsole() {}

// revealPath shows a file selected in the system file manager.
func revealPath(p string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", "-R", p).Start()
	}
	// The FileManager1 D-Bus interface (Nautilus, Dolphin, Nemo...) can select the item.
	if hasExe("gdbus") {
		u := (&url.URL{Scheme: "file", Path: p}).String()
		err := exec.Command("gdbus", "call", "--session",
			"--dest", "org.freedesktop.FileManager1",
			"--object-path", "/org/freedesktop/FileManager1",
			"--method", "org.freedesktop.FileManager1.ShowItems",
			"['"+u+"']", "").Run()
		if err == nil {
			return nil
		}
	}
	return exec.Command("xdg-open", filepath.Dir(p)).Start()
}

func openFolder(p string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", p).Start()
	}
	return exec.Command("xdg-open", p).Start()
}
