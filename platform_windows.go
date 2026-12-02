//go:build windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	createNoWindow        = 0x08000000
	createNewProcessGroup = 0x00000200
)

// isTerminal reports whether f is a console. (os.SameFile cannot tell a
// console from NUL on Windows: both report zero file ids.)
func isTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

// hideWindow keeps console tools (powershell, rundll32...) from flashing a window.
func hideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}

// detach starts the background service with a hidden console of its own,
// so closing the current window does not stop it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow | createNewProcessGroup}
}

// pauseIfOwnConsole keeps the window open when ferry.exe was double-clicked,
// so the user can read the last message.
func pauseIfOwnConsole() {
	if !pauseOnExit {
		return
	}
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	var ids [4]uint32
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	if n == 1 {
		fmt.Print("\n按回车键关闭窗口...")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
}

func revealPath(p string) error {
	cmd := exec.Command("explorer")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer /select,"` + p + `"`}
	return cmd.Start()
}

func openFolder(p string) error {
	return exec.Command("explorer", p).Start()
}
