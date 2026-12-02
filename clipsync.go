package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

type ClipData struct {
	Kind string // "text" (UTF-8) or "image" (PNG)
	Data []byte
}

// clipBackend is one platform's clipboard. Poll returns the current syncable
// content (nil when the clipboard is empty or holds something we do not
// sync, such as copied files or password-manager secrets). It may return
// unchanged=true to say, cheaply, that nothing changed since the last Poll;
// force=true asks for a real read regardless.
type clipBackend interface {
	Name() string
	Poll(force bool) (cd *ClipData, unchanged bool, err error)
	Write(cd *ClipData) error
}

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

func newClipBackend() (clipBackend, error) {
	v := os.Getenv("FERRY_CLIPBOARD")
	switch {
	case v == "none":
		return nil, errors.New("已通过 FERRY_CLIPBOARD=none 关闭")
	case strings.HasPrefix(v, "file:"):
		return &fileBackend{path: v[len("file:"):]}, nil
	}
	return newPlatformClipboard()
}

// ClipSync watches the local clipboard and pushes changes to peers, while
// making sure content that just arrived from a peer is not echoed back.
type ClipSync struct {
	d    *Daemon
	be   clipBackend
	beMu sync.Mutex // serialises backend calls

	mu         sync.Mutex
	lastHash   string
	primed     bool
	echo       map[string]bool // hashes of the latest remote write (as sent and as read back)
	lastRemote time.Time       // when the latest remote image was written
	lastErr    string
}

func (d *Daemon) startClipboard() {
	be, err := newClipBackend()
	if err != nil {
		d.mu.Lock()
		d.clipErr = err.Error()
		d.mu.Unlock()
		log.Printf("剪贴板同步不可用: %v（文件传输不受影响）", err)
		return
	}
	d.clip = &ClipSync{d: d, be: be, echo: map[string]bool{}}
	log.Printf("剪贴板后端: %s", be.Name())
	go d.clip.run()
}

func (c *ClipSync) run() {
	interval := 400 * time.Millisecond
	if runtime.GOOS == "linux" {
		interval = 500 * time.Millisecond // each poll runs xclip, keep it light
	}
	for {
		select {
		case <-c.d.quit:
			return
		case <-time.After(interval):
		}
		c.beMu.Lock()
		cd, unchanged, err := c.be.Poll(false)
		c.beMu.Unlock()
		if err != nil {
			if msg := err.Error(); msg != c.lastErr {
				c.lastErr = msg
				log.Printf("读取剪贴板出错: %v", err)
			}
			continue
		}
		c.lastErr = ""
		if !unchanged {
			c.observe(cd)
		}
	}
}

func clipHash(cd *ClipData) string {
	h := sha256.New()
	h.Write([]byte(cd.Kind))
	h.Write([]byte{0})
	h.Write(cd.Data)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (c *ClipSync) observe(cd *ClipData) {
	c.mu.Lock()
	if cd == nil || len(cd.Data) == 0 {
		c.lastHash, c.primed = "", true
		c.mu.Unlock()
		return
	}
	h := clipHash(cd)
	if h == c.lastHash {
		c.mu.Unlock()
		return
	}
	c.lastHash = h
	if !c.primed { // whatever was on the clipboard at startup is not "a copy"
		c.primed = true
		c.mu.Unlock()
		return
	}
	if c.echo[h] {
		c.mu.Unlock()
		return
	}
	// Some systems re-encode images when we put them on the clipboard; a
	// different image right after a remote image write is that echo, not the user.
	if cd.Kind == "image" && time.Since(c.lastRemote) < 1500*time.Millisecond {
		c.echo[h] = true
		c.mu.Unlock()
		return
	}
	c.echo = map[string]bool{}
	c.mu.Unlock()
	c.d.onLocalClip(cd)
}

// applyRemote puts content received from a peer onto the local clipboard.
func (c *ClipSync) applyRemote(cd *ClipData) error {
	cd = localizeClip(cd)
	h := clipHash(cd)
	c.mu.Lock()
	c.echo = map[string]bool{h: true}
	if cd.Kind == "image" {
		c.lastRemote = time.Now()
	}
	c.mu.Unlock()

	c.beMu.Lock()
	err := c.be.Write(cd)
	var back *ClipData
	if err == nil {
		time.Sleep(80 * time.Millisecond)
		back, _, _ = c.be.Poll(true)
	}
	c.beMu.Unlock()
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.lastHash, c.primed = h, true
	if back != nil && len(back.Data) > 0 {
		hb := clipHash(back)
		c.echo[hb] = true
		c.lastHash = hb
	}
	c.mu.Unlock()
	return nil
}

// setLocal writes to the local clipboard as if the user had copied it, so
// it is also synced to peers.
func (c *ClipSync) setLocal(cd *ClipData) error {
	c.beMu.Lock()
	defer c.beMu.Unlock()
	return c.be.Write(localizeClip(cd))
}

func (c *ClipSync) readNow() (*ClipData, error) {
	c.beMu.Lock()
	defer c.beMu.Unlock()
	cd, _, err := c.be.Poll(true)
	return cd, err
}

// localizeClip converts line endings to the local convention.
func localizeClip(cd *ClipData) *ClipData {
	if cd.Kind != "text" {
		return cd
	}
	s := strings.ReplaceAll(string(cd.Data), "\r\n", "\n")
	if runtime.GOOS == "windows" {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	return &ClipData{Kind: "text", Data: []byte(s)}
}

func (d *Daemon) syncAllowed(kind string) bool {
	cfg := d.settings()
	return cfg.ClipboardSync && (kind == "text" || cfg.ClipboardImages)
}

func (d *Daemon) onLocalClip(cd *ClipData) {
	if !d.syncAllowed(cd.Kind) {
		return
	}
	if (cd.Kind == "text" && len(cd.Data) > maxClipText) || (cd.Kind == "image" && len(cd.Data) > maxClipImage) {
		log.Printf("剪贴板内容过大（%d 字节），不同步", len(cd.Data))
		return
	}
	select {
	case d.clipQ <- cd:
	default:
		log.Printf("剪贴板同步队列已满，丢弃一次变化")
	}
}

// clipPusher sends local clipboard changes one at a time, in order, so a
// slow peer can never end up with an older copy than a newer one.
func (d *Daemon) clipPusher() {
	for {
		select {
		case <-d.quit:
			return
		case cd := <-d.clipQ:
			it := d.addClip("本机", true, cd, "")
			ok, total := d.pushClip(cd, false, "")
			switch {
			case total == 0:
				d.setClipNote(it, "没有在线设备")
			case ok == total:
				d.setClipNote(it, fmt.Sprintf("已同步到 %d 台设备", ok))
			default:
				d.setClipNote(it, fmt.Sprintf("已同步到 %d/%d 台设备", ok, total))
			}
		}
	}
}

// ---- file backend (tests, or headless machines) ----

type fileBackend struct {
	path string
	mod  time.Time
	size int64
}

func (f *fileBackend) Name() string { return "file:" + f.path }

func (f *fileBackend) Poll(force bool) (*ClipData, bool, error) {
	fi, err := os.Stat(f.path)
	if err != nil {
		return nil, false, nil
	}
	if !force && fi.ModTime().Equal(f.mod) && fi.Size() == f.size {
		return nil, true, nil
	}
	f.mod, f.size = fi.ModTime(), fi.Size()
	b, err := os.ReadFile(f.path)
	if err != nil {
		return nil, false, err
	}
	if bytes.HasPrefix(b, pngMagic) {
		return &ClipData{Kind: "image", Data: b}, false, nil
	}
	return &ClipData{Kind: "text", Data: b}, false, nil
}

func (f *fileBackend) Write(cd *ClipData) error {
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, cd.Data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}
