//go:build windows

package main

import (
	"errors"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

// Windows clipboard through user32/kernel32 directly (no cgo). Change
// detection uses GetClipboardSequenceNumber, which costs nothing to poll.

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pOpenClipboard              = user32.NewProc("OpenClipboard")
	pCloseClipboard             = user32.NewProc("CloseClipboard")
	pEmptyClipboard             = user32.NewProc("EmptyClipboard")
	pGetClipboardData           = user32.NewProc("GetClipboardData")
	pSetClipboardData           = user32.NewProc("SetClipboardData")
	pIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	pGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	pRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")

	pGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	pGlobalFree   = kernel32.NewProc("GlobalFree")
	pGlobalLock   = kernel32.NewProc("GlobalLock")
	pGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	pGlobalSize   = kernel32.NewProc("GlobalSize")
)

const (
	cfDIB         = 8
	cfUnicodeText = 13
	cfHDROP       = 15
	cfDIBV5       = 17
	gmemMoveable  = 0x0002
)

type winBackend struct {
	seq     uintptr
	cfPNG   uint32
	cfPNG2  uint32
	cfSkip1 uint32 // ExcludeClipboardContentFromMonitorProcessing (password managers)
	cfSkip2 uint32 // Clipboard Viewer Ignore (KeePass and others)
}

func registerFormat(name string) uint32 {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, _ := pRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}

func newPlatformClipboard() (clipBackend, error) {
	return &winBackend{
		seq:     ^uintptr(0),
		cfPNG:   registerFormat("PNG"),
		cfPNG2:  registerFormat("image/png"),
		cfSkip1: registerFormat("ExcludeClipboardContentFromMonitorProcessing"),
		cfSkip2: registerFormat("Clipboard Viewer Ignore"),
	}, nil
}

func (b *winBackend) Name() string { return "Windows 剪贴板" }

// toPtr converts memory returned by GlobalLock (not Go-managed) into a pointer.
func toPtr(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }

func openClipboard() error {
	for i := 0; i < 25; i++ {
		if r, _, _ := pOpenClipboard.Call(0); r != 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("剪贴板正被其他程序占用")
}

func formatAvailable(f uint32) bool {
	if f == 0 {
		return false
	}
	r, _, _ := pIsClipboardFormatAvailable.Call(uintptr(f))
	return r != 0
}

func readFormat(f uint32) []byte {
	h, _, _ := pGetClipboardData.Call(uintptr(f))
	if h == 0 {
		return nil
	}
	size, _, _ := pGlobalSize.Call(h)
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return nil
	}
	defer pGlobalUnlock.Call(h)
	src := unsafe.Slice((*byte)(toPtr(p)), int(size))
	out := make([]byte, len(src))
	copy(out, src)
	return out
}

func (b *winBackend) Poll(force bool) (*ClipData, bool, error) {
	seq, _, _ := pGetClipboardSequenceNumber.Call()
	if !force && seq == b.seq {
		return nil, true, nil
	}
	kind, raw, err := b.grab()
	if err != nil {
		return nil, true, err // retry on the next tick
	}
	b.seq = seq
	switch kind {
	case "text":
		u := make([]uint16, len(raw)/2)
		for i := range u {
			u[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
		}
		for i, c := range u {
			if c == 0 {
				u = u[:i]
				break
			}
		}
		return &ClipData{Kind: "text", Data: []byte(string(utf16.Decode(u)))}, false, nil
	case "png":
		if data := trimPNG(raw); data != nil {
			return &ClipData{Kind: "image", Data: data}, false, nil
		}
	case "dib":
		if data, err := dibToPNG(raw); err == nil {
			return &ClipData{Kind: "image", Data: data}, false, nil
		}
	}
	return nil, false, nil
}

// grab copies the raw clipboard bytes while holding the clipboard as briefly
// as possible; conversion happens after it is released.
func (b *winBackend) grab() (kind string, raw []byte, err error) {
	runtime.LockOSThread() // the clipboard is opened per thread
	defer runtime.UnlockOSThread()
	if err := openClipboard(); err != nil {
		return "", nil, err
	}
	defer pCloseClipboard.Call()
	if formatAvailable(b.cfSkip1) || formatAvailable(b.cfSkip2) || formatAvailable(cfHDROP) {
		return "", nil, nil
	}
	if formatAvailable(cfUnicodeText) {
		return "text", readFormat(cfUnicodeText), nil
	}
	for _, f := range []uint32{b.cfPNG, b.cfPNG2} {
		if formatAvailable(f) {
			if raw := readFormat(f); len(raw) > 0 {
				return "png", raw, nil
			}
		}
	}
	for _, f := range []uint32{cfDIB, cfDIBV5} {
		if formatAvailable(f) {
			if raw := readFormat(f); len(raw) > 0 {
				return "dib", raw, nil
			}
		}
	}
	return "", nil, nil
}

func (b *winBackend) Write(cd *ClipData) error {
	type item struct {
		f    uint32
		data []byte
	}
	var items []item
	switch cd.Kind {
	case "text":
		u := utf16.Encode([]rune(strings.ReplaceAll(string(cd.Data), "\x00", "")))
		u = append(u, 0)
		buf := make([]byte, len(u)*2)
		for i, c := range u {
			buf[2*i], buf[2*i+1] = byte(c), byte(c>>8)
		}
		items = append(items, item{cfUnicodeText, buf})
	case "image":
		// "PNG" keeps transparency for browsers/Office; CF_DIB is what Paint,
		// WeChat and older apps read.
		if b.cfPNG != 0 {
			items = append(items, item{b.cfPNG, cd.Data})
		}
		if dib, err := pngToDIB(cd.Data); err == nil {
			items = append(items, item{cfDIB, dib})
		}
	}
	if len(items) == 0 {
		return errors.New("无法转换剪贴板内容")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := openClipboard(); err != nil {
		return err
	}
	defer pCloseClipboard.Call()
	pEmptyClipboard.Call()
	for _, it := range items {
		h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(it.data)))
		if h == 0 {
			return errors.New("GlobalAlloc 失败")
		}
		p, _, _ := pGlobalLock.Call(h)
		if p == 0 {
			pGlobalFree.Call(h)
			return errors.New("GlobalLock 失败")
		}
		copy(unsafe.Slice((*byte)(toPtr(p)), len(it.data)), it.data)
		pGlobalUnlock.Call(h)
		if r, _, _ := pSetClipboardData.Call(uintptr(it.f), h); r == 0 {
			pGlobalFree.Call(h)
			return errors.New("SetClipboardData 失败")
		}
	}
	return nil
}
