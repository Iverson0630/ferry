//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Linux has no clipboard API without cgo, so we drive the standard tools.
// xclip is preferred whenever an X display exists, which includes GNOME on
// Wayland (via XWayland); polling wl-paste there would flash a window.
func newPlatformClipboard() (clipBackend, error) {
	x11 := os.Getenv("DISPLAY") != ""
	wl := os.Getenv("WAYLAND_DISPLAY") != ""
	switch {
	case x11 && hasExe("xclip"):
		return &xclipBackend{}, nil
	case wl && hasExe("wl-paste") && hasExe("wl-copy"):
		return &wlBackend{}, nil
	case x11 && hasExe("xsel"):
		return &xselBackend{}, nil
	case !x11 && !wl:
		return nil, errors.New("没有检测到图形桌面（DISPLAY / WAYLAND_DISPLAY 未设置）")
	}
	return nil, errors.New("未找到剪贴板工具，请安装: sudo apt install xclip")
}

func runOut(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

// runInput feeds data to a tool such as `xclip -i` or `wl-copy`. These fork
// a background process that keeps serving the selection, so stdout/stderr
// must stay unconnected or Wait would block until that process exits.
func runInput(data []byte, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New(name + " 超时")
	}
}

var textTargets = []string{"UTF8_STRING", "text/plain;charset=utf-8", "STRING", "TEXT", "text/plain"}

func classifyTargets(list []string) (skip bool, textTarget string, hasPNG bool) {
	set := map[string]bool{}
	for _, t := range list {
		set[strings.TrimSpace(t)] = true
	}
	// KeePassXC and other password managers mark secrets; Nautilus/Dolphin mark copied files.
	if set["x-kde-passwordManagerHint"] || set["x-special/gnome-copied-files"] || set["application/x-kde-cutselection"] {
		return true, "", false
	}
	for _, t := range textTargets {
		if set[t] {
			return false, t, set["image/png"]
		}
	}
	return false, "", set["image/png"]
}

// ---- xclip ----

type xclipBackend struct {
	imgTok string
	imgAt  time.Time
}

func (b *xclipBackend) Name() string { return "xclip" }

func xclipArgs(extra ...string) []string {
	return append([]string{"-selection", "clipboard"}, extra...)
}

func (b *xclipBackend) Poll(force bool) (*ClipData, bool, error) {
	out, err := runOut(2*time.Second, "xclip", xclipArgs("-o", "-t", "TARGETS")...)
	if err != nil {
		return nil, false, nil // nobody owns the clipboard
	}
	skip, textT, hasPNG := classifyTargets(strings.Split(string(out), "\n"))
	switch {
	case skip:
		return nil, false, nil
	case textT != "":
		data, err := runOut(3*time.Second, "xclip", xclipArgs("-o", "-t", textT)...)
		if err != nil {
			return nil, false, nil
		}
		return &ClipData{Kind: "text", Data: data}, false, nil
	case hasPNG:
		// Re-reading a large image every poll is wasteful. The TIMESTAMP
		// target changes whenever a new owner takes the clipboard; when the
		// owner does not support it, fall back to re-reading every 2 s.
		tok := string(out)
		ts, tsErr := runOut(time.Second, "xclip", xclipArgs("-o", "-t", "TIMESTAMP")...)
		reliable := tsErr == nil && len(bytes.Trim(ts, "\x00 \n")) > 0
		if reliable {
			tok += "|" + string(ts)
		}
		if !force && tok == b.imgTok && (reliable || time.Since(b.imgAt) < 2*time.Second) {
			return nil, true, nil
		}
		data, err := runOut(5*time.Second, "xclip", xclipArgs("-o", "-t", "image/png")...)
		if err != nil || !bytes.HasPrefix(data, pngMagic) {
			return nil, false, nil
		}
		b.imgTok, b.imgAt = tok, time.Now()
		return &ClipData{Kind: "image", Data: data}, false, nil
	}
	return nil, false, nil
}

func (b *xclipBackend) Write(cd *ClipData) error {
	if cd.Kind == "image" {
		return runInput(cd.Data, "xclip", xclipArgs("-i", "-t", "image/png")...)
	}
	return runInput(cd.Data, "xclip", xclipArgs("-i")...)
}

// ---- wl-clipboard ----

type wlBackend struct {
	imgTok string
	imgAt  time.Time
}

func (b *wlBackend) Name() string { return "wl-clipboard" }

func (b *wlBackend) Poll(force bool) (*ClipData, bool, error) {
	out, err := runOut(2*time.Second, "wl-paste", "--list-types")
	if err != nil {
		return nil, false, nil
	}
	types := strings.Split(string(out), "\n")
	skip, textT, hasPNG := classifyTargets(types)
	for _, t := range types {
		if strings.TrimSpace(t) == "text/uri-list" && textT == "" {
			skip = true
		}
	}
	switch {
	case skip:
		return nil, false, nil
	case textT != "":
		data, err := runOut(3*time.Second, "wl-paste", "--no-newline", "--type", textT)
		if err != nil {
			return nil, false, nil
		}
		return &ClipData{Kind: "text", Data: data}, false, nil
	case hasPNG:
		tok := string(out)
		if !force && tok == b.imgTok && time.Since(b.imgAt) < 2*time.Second {
			return nil, true, nil
		}
		data, err := runOut(5*time.Second, "wl-paste", "--type", "image/png")
		if err != nil || !bytes.HasPrefix(data, pngMagic) {
			return nil, false, nil
		}
		b.imgTok, b.imgAt = tok, time.Now()
		return &ClipData{Kind: "image", Data: data}, false, nil
	}
	return nil, false, nil
}

func (b *wlBackend) Write(cd *ClipData) error {
	if cd.Kind == "image" {
		return runInput(cd.Data, "wl-copy", "--type", "image/png")
	}
	return runInput(cd.Data, "wl-copy")
}

// ---- xsel (text only) ----

type xselBackend struct{}

func (xselBackend) Name() string { return "xsel（仅文本）" }

func (xselBackend) Poll(bool) (*ClipData, bool, error) {
	data, err := runOut(2*time.Second, "xsel", "--clipboard", "--output")
	if err != nil || len(data) == 0 {
		return nil, false, nil
	}
	return &ClipData{Kind: "text", Data: data}, false, nil
}

func (xselBackend) Write(cd *ClipData) error {
	if cd.Kind != "text" {
		return errors.New("xsel 不支持图片，请安装 xclip")
	}
	return runInput(cd.Data, "xsel", "--clipboard", "--input")
}
