package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

type Daemon struct {
	cfg  *Config
	keys *Keys
	me   Hello

	udp *net.UDPConn
	tcp net.Listener
	web *http.Server

	mu        sync.Mutex // guards peers, transfers, clips, stages, me, cfg fields changed at runtime
	peers     map[string]*Peer
	transfers []*Transfer
	clips     []*ClipItem
	stages    map[string]*Stage
	seq       atomic.Int64

	clip    *ClipSync
	clipErr string
	clipQ   chan *ClipData

	quit     chan struct{}
	quitOnce sync.Once
}

type Transfer struct {
	ID      string
	Dir     string // "send" or "recv"
	Peer    string
	Title   string
	Count   int
	Total   int64
	Status  string // "active", "done", "failed"
	Error   string
	Started int64
	Ended   int64
	reveal  string
	done    atomic.Int64
}

type TransferView struct {
	ID        string `json:"id"`
	Dir       string `json:"dir"`
	Peer      string `json:"peer"`
	Title     string `json:"title"`
	Count     int    `json:"count"`
	Total     int64  `json:"total"`
	Done      int64  `json:"done"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Started   int64  `json:"started"`
	Ended     int64  `json:"ended,omitempty"`
	CanReveal bool   `json:"can_reveal"`
}

type ClipItem struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	Local   bool   `json:"local"`
	Kind    string `json:"kind"`
	Preview string `json:"preview,omitempty"`
	Size    int    `json:"size"`
	Time    int64  `json:"time"`
	Note    string `json:"note,omitempty"`
	HasData bool   `json:"has_data"`
	data    []byte
}

type Stage struct {
	ID      string   `json:"id"`
	Paths   []string `json:"paths"`
	Title   string   `json:"title"`
	Count   int      `json:"count"`
	Total   int64    `json:"total"`
	Created int64    `json:"created"`
}

func nowMs() int64 { return time.Now().UnixMilli() }

func (d *Daemon) nextID(prefix string) string {
	return prefix + strconv.FormatInt(d.seq.Add(1), 36)
}

func cmdDaemon() {
	cfg, err := loadConfig()
	if err != nil {
		if os.IsNotExist(err) {
			die("尚未配对，请先在终端运行: ferry setup")
		}
		die("%v", err)
	}
	runDaemon(cfg, false)
}

func runDaemon(cfg *Config, openUI bool) {
	if pingDaemon(cfg) == nil {
		fmt.Println("Ferry 已在运行。")
		if openUI {
			_ = openURL(uiURL(cfg))
		}
		return
	}
	setupLogFile()
	d := &Daemon{
		cfg:    cfg,
		keys:   deriveKeys(cfg.Code),
		peers:  map[string]*Peer{},
		stages: map[string]*Stage{},
		clipQ:  make(chan *ClipData, 32),
		quit:   make(chan struct{}),
	}
	d.me = Hello{ID: cfg.DeviceID, Name: cfg.Name, OS: runtime.GOOS, Port: cfg.Port, Version: appVersion}
	if err := d.startTCP(); err != nil {
		die("无法监听 TCP 端口 %d: %v", cfg.Port, err)
	}
	if err := d.startDiscovery(); err != nil {
		die("无法监听 UDP 端口 %d: %v", cfg.Port, err)
	}
	if err := d.startHTTP(); err != nil {
		die("无法启动界面服务 127.0.0.1:%d: %v", cfg.UIPort, err)
	}
	go d.clipPusher()
	d.startClipboard()
	log.Printf("Ferry %s 已启动: 设备名 %q, 端口 %d, 界面 %s", appVersion, cfg.Name, cfg.Port, uiURL(cfg))
	if openUI {
		go func() { _ = openURL(uiURL(cfg)) }()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-d.quit:
	}
	d.shutdown()
}

func (d *Daemon) stop() { d.quitOnce.Do(func() { close(d.quit) }) }

func (d *Daemon) shutdown() {
	d.stop()
	d.sendBeacon(nil, false, true)
	if d.tcp != nil {
		d.tcp.Close()
	}
	if d.udp != nil {
		d.udp.Close()
	}
	if d.web != nil {
		d.web.Close()
	}
	log.Printf("Ferry 已退出")
	os.Exit(0)
}

func setupLogFile() {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return
	}
	p := logPath()
	if fi, err := os.Stat(p); err == nil && fi.Size() > 2<<20 {
		_ = os.Rename(p, p+".old")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	// File first: a detached process may have no usable stderr, and
	// MultiWriter stops at the first failing writer.
	log.SetOutput(io.MultiWriter(f, os.Stderr))
}

func (d *Daemon) hello() Hello {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.me
}

func (d *Daemon) downloadDir() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.DownloadDir
}

func (d *Daemon) settings() Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return *d.cfg
}

// ---- transfers ----

func (d *Daemon) newTransfer(dir, peer, title string, count int, total int64) *Transfer {
	t := &Transfer{ID: d.nextID("t"), Dir: dir, Peer: peer, Title: title, Count: count, Total: total, Status: "active", Started: nowMs()}
	d.mu.Lock()
	d.transfers = append(d.transfers, t)
	if len(d.transfers) > 60 {
		for i, old := range d.transfers {
			if old.Status != "active" {
				d.transfers = append(d.transfers[:i], d.transfers[i+1:]...)
				break
			}
		}
	}
	d.mu.Unlock()
	return t
}

func (d *Daemon) finishTransfer(t *Transfer, err error, reveal string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.Ended = nowMs()
	if err != nil {
		t.Status, t.Error = "failed", err.Error()
	} else {
		t.Status, t.reveal = "done", reveal
	}
}

func (d *Daemon) revealTarget(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, t := range d.transfers {
		if t.ID == id {
			return t.reveal
		}
	}
	return ""
}

// ---- clipboard history ----

const clipHistory = 30

func (d *Daemon) addClip(from string, local bool, cd *ClipData, note string) *ClipItem {
	it := &ClipItem{ID: d.nextID("c"), From: from, Local: local, Kind: cd.Kind, Size: len(cd.Data), Time: nowMs(), Note: note, data: cd.Data}
	if cd.Kind == "text" {
		it.Preview = previewText(cd.Data, 400)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clips = append(d.clips, it)
	if len(d.clips) > clipHistory {
		d.clips = d.clips[len(d.clips)-clipHistory:]
	}
	// Keep the payload of only the newest few images to bound memory.
	images := 0
	for i := len(d.clips) - 1; i >= 0; i-- {
		if c := d.clips[i]; c.Kind == "image" && c.data != nil {
			if images++; images > 6 {
				c.data = nil
			}
		}
	}
	return it
}

func (d *Daemon) setClipNote(it *ClipItem, note string) {
	d.mu.Lock()
	it.Note = note
	d.mu.Unlock()
}

func (d *Daemon) findClip(id string) *ClipItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.clips {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func previewText(b []byte, max int) string {
	if !utf8.Valid(b) {
		b = []byte(string([]rune(string(b))))
	}
	s := string(b)
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

// ---- state for the UI ----

type StateView struct {
	Me          Hello          `json:"me"`
	Code        string         `json:"code"`
	Peers       []Peer         `json:"peers"`
	Transfers   []TransferView `json:"transfers"`
	Clips       []ClipItem     `json:"clips"`
	Stages      []Stage        `json:"stages"`
	Settings    SettingsView   `json:"settings"`
	Clipboard   string         `json:"clipboard"`
	ClipError   string         `json:"clipboard_error,omitempty"`
	DownloadDir string         `json:"download_dir"`
	Version     string         `json:"version"`
}

type SettingsView struct {
	ClipboardSync   bool `json:"clipboard_sync"`
	ClipboardImages bool `json:"clipboard_images"`
	Notify          bool `json:"notify"`
}

func (d *Daemon) state() StateView {
	peers := d.peerList()
	if peers == nil {
		peers = []Peer{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := StateView{
		Me:          d.me,
		Code:        formatCode(d.cfg.Code),
		Peers:       peers,
		Transfers:   []TransferView{},
		Clips:       []ClipItem{},
		Stages:      []Stage{},
		Settings:    SettingsView{d.cfg.ClipboardSync, d.cfg.ClipboardImages, d.cfg.Notify},
		ClipError:   d.clipErr,
		DownloadDir: d.cfg.DownloadDir,
		Version:     appVersion,
	}
	if d.clip != nil {
		st.Clipboard = d.clip.be.Name()
	}
	for _, t := range d.transfers {
		st.Transfers = append(st.Transfers, TransferView{
			ID: t.ID, Dir: t.Dir, Peer: t.Peer, Title: t.Title, Count: t.Count, Total: t.Total,
			Done: t.done.Load(), Status: t.Status, Error: t.Error, Started: t.Started, Ended: t.Ended,
			CanReveal: t.Dir == "recv" && t.Status == "done",
		})
	}
	for _, c := range d.clips {
		v := *c
		v.HasData = c.data != nil
		st.Clips = append(st.Clips, v)
	}
	for _, s := range d.stages {
		st.Stages = append(st.Stages, *s)
	}
	return st
}

func uiURL(cfg *Config) string { return fmt.Sprintf("http://127.0.0.1:%d/", cfg.UIPort) }

func (d *Daemon) iconFile() string {
	p := filepath.Join(configDir(), "icon.png")
	if _, err := os.Stat(p); err != nil {
		_ = os.WriteFile(p, iconPNG, 0o644)
	}
	return p
}
