package main

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web/icon.svg
var iconSVG []byte

//go:embed web/icon.png
var iconPNG []byte

func (d *Daemon) startHTTP() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /icon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Write(iconSVG)
	})
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]any{"app": "ferry", "version": appVersion})
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { respond(w, d.state()) })
	mux.HandleFunc("POST /api/send", d.hSend)
	mux.HandleFunc("POST /api/stage", d.hStage)
	mux.HandleFunc("POST /api/stage/send", d.hStageSend)
	mux.HandleFunc("POST /api/stage/cancel", d.hStageCancel)
	mux.HandleFunc("POST /api/upload", d.hUpload)
	mux.HandleFunc("POST /api/text", d.hText)
	mux.HandleFunc("POST /api/clip/copy", d.hClipCopy)
	mux.HandleFunc("POST /api/clip/push", d.hClipPush)
	mux.HandleFunc("GET /api/clip/raw", d.hClipRaw)
	mux.HandleFunc("POST /api/settings", d.hSettings)
	mux.HandleFunc("POST /api/reveal", d.hReveal)
	mux.HandleFunc("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]any{"ok": true})
		go d.stop()
	})
	ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(d.cfg.UIPort))
	if err != nil {
		return err
	}
	d.web = &http.Server{Handler: guard(mux)}
	go func() { _ = d.web.Serve(ln) }()
	return nil
}

// guard rejects requests that did not come from this machine's own UI or
// CLI: the Host check defeats DNS rebinding, and the custom header cannot be
// sent cross-origin without a CORS preflight, which we never approve.
func guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			host = hh
		}
		if host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("X-Ferry") != "1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(v)
}

// POST /api/send {to, paths}: send local files (used by the CLI).
func (d *Daemon) hSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To    string   `json:"to"`
		Paths []string `json:"paths"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	p, err := d.findPeer(req.To)
	if err != nil {
		fail(w, 400, err)
		return
	}
	items, total, title, err := collectItems(req.Paths)
	if err != nil {
		fail(w, 400, err)
		return
	}
	t := d.startSend(p, items, total, title, false)
	respond(w, map[string]any{"id": t.ID, "peer": p.Name})
}

// POST /api/stage {paths}: files chosen from a context menu or the Dock.
// With exactly one device online they go straight there (AirDrop-style);
// otherwise they wait in the UI for the user to pick a device.
func (d *Daemon) hStage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	items, total, title, err := collectItems(req.Paths)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if online := d.onlinePeers(); len(online) == 1 {
		t := d.startSend(online[0], items, total, title, true)
		if d.settings().Notify {
			notify("Ferry", fmt.Sprintf("正在发送 %s → %s", title, online[0].Name), d.iconFile())
		}
		respond(w, map[string]any{"sent": true, "id": t.ID, "peer": online[0].Name})
		return
	}
	st := &Stage{ID: randHex(4), Paths: req.Paths, Title: title, Count: countFiles(items), Total: total, Created: nowMs()}
	d.mu.Lock()
	d.stages[st.ID] = st
	d.mu.Unlock()
	respond(w, map[string]any{"stage": st.ID})
}

func (d *Daemon) takeStage(id string) *Stage {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stages[id]
	delete(d.stages, id)
	return st
}

func (d *Daemon) hStageSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
		To string `json:"to"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	p, err := d.findPeer(req.To)
	if err != nil {
		fail(w, 400, err)
		return
	}
	st := d.takeStage(req.ID)
	if st == nil {
		fail(w, 404, errors.New("待发送的文件已失效"))
		return
	}
	items, total, title, err := collectItems(st.Paths)
	if err != nil {
		fail(w, 400, err)
		return
	}
	t := d.startSend(p, items, total, title, false)
	respond(w, map[string]any{"id": t.ID})
}

func (d *Daemon) hStageCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	_ = decode(r, &req)
	d.takeStage(req.ID)
	respond(w, map[string]any{"ok": true})
}

// POST /api/upload?to=ID: files dragged into the browser. The body is
// [4-byte big-endian manifest length][manifest JSON][file bytes in order].
func (d *Daemon) hUpload(w http.ResponseWriter, r *http.Request) {
	p, err := d.findPeer(r.URL.Query().Get("to"))
	if err != nil {
		fail(w, 400, err)
		return
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r.Body, hdr[:]); err != nil {
		fail(w, 400, err)
		return
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > 32<<20 {
		fail(w, 400, errors.New("manifest too large"))
		return
	}
	mb := make([]byte, n)
	if _, err := io.ReadFull(r.Body, mb); err != nil {
		fail(w, 400, err)
		return
	}
	var man struct {
		Items []struct {
			Path  string `json:"path"`
			Size  int64  `json:"size"`
			MTime int64  `json:"mtime"`
			Dir   bool   `json:"dir"`
		} `json:"items"`
	}
	if err := json.Unmarshal(mb, &man); err != nil {
		fail(w, 400, err)
		return
	}
	var items []sendItem
	var total int64
	var tops []string
	seen := map[string]bool{}
	for _, it := range man.Items {
		parts, err := sanitizeRelPath(it.Path)
		if err != nil || it.Size < 0 {
			fail(w, 400, fmt.Errorf("非法路径 %q", it.Path))
			return
		}
		if !seen[parts[0]] {
			seen[parts[0]] = true
			tops = append(tops, parts[0])
		}
		items = append(items, sendItem{rel: strings.Join(parts, "/"), size: it.Size, dir: it.Dir, mtime: it.MTime})
		if !it.Dir {
			total += it.Size
		}
	}
	if len(items) == 0 {
		fail(w, 400, errors.New("没有文件"))
		return
	}
	t := d.newTransfer("send", p.Name, batchTitle(tops), countFiles(items), total)
	if err := d.sendItems(p, items, r.Body, t); err != nil {
		fail(w, 502, err)
		return
	}
	respond(w, map[string]any{"ok": true, "id": t.ID})
}

// POST /api/text {text, to?}: push text to peers' clipboards right now.
func (d *Daemon) hText(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
		To   string `json:"to"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	if req.Text == "" {
		fail(w, 400, errors.New("文本为空"))
		return
	}
	d.pushManual(w, &ClipData{Kind: "text", Data: []byte(req.Text)}, req.To)
}

// POST /api/clip/push {to?}: send whatever is on this machine's clipboard.
func (d *Daemon) hClipPush(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To string `json:"to"`
	}
	_ = decode(r, &req)
	if d.clip == nil {
		fail(w, 400, errors.New("本机剪贴板不可用"))
		return
	}
	cd, err := d.clip.readNow()
	if err != nil {
		fail(w, 500, err)
		return
	}
	if cd == nil || len(cd.Data) == 0 {
		fail(w, 400, errors.New("剪贴板里没有可发送的文本或图片"))
		return
	}
	d.pushManual(w, cd, req.To)
}

func (d *Daemon) pushManual(w http.ResponseWriter, cd *ClipData, to string) {
	if to != "" {
		if _, err := d.findPeer(to); err != nil {
			fail(w, 400, err)
			return
		}
	}
	ok, total := d.pushClip(cd, true, to)
	if total == 0 {
		fail(w, 400, errors.New("没有在线设备"))
		return
	}
	d.addClip("本机", true, cd, fmt.Sprintf("已手动发送到 %d 台设备", ok))
	if ok == 0 {
		fail(w, 502, errors.New("发送失败，请查看日志"))
		return
	}
	respond(w, map[string]any{"sent": ok, "total": total})
}

func (d *Daemon) hClipCopy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	_ = decode(r, &req)
	it := d.findClip(req.ID)
	if it == nil || it.data == nil {
		fail(w, 404, errors.New("这条记录的内容已不在内存中"))
		return
	}
	if d.clip == nil {
		fail(w, 400, errors.New("本机剪贴板不可用"))
		return
	}
	if err := d.clip.setLocal(&ClipData{Kind: it.Kind, Data: it.data}); err != nil {
		fail(w, 500, err)
		return
	}
	respond(w, map[string]any{"ok": true})
}

func (d *Daemon) hClipRaw(w http.ResponseWriter, r *http.Request) {
	it := d.findClip(r.URL.Query().Get("id"))
	if it == nil || it.data == nil {
		http.NotFound(w, r)
		return
	}
	if it.Kind == "image" {
		w.Header().Set("Content-Type", "image/png")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "max-age=3600")
	w.Write(it.data)
}

func (d *Daemon) hSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClipboardSync   *bool   `json:"clipboard_sync"`
		ClipboardImages *bool   `json:"clipboard_images"`
		Notify          *bool   `json:"notify"`
		Name            *string `json:"name"`
		DownloadDir     *string `json:"download_dir"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	d.mu.Lock()
	if req.ClipboardSync != nil {
		d.cfg.ClipboardSync = *req.ClipboardSync
	}
	if req.ClipboardImages != nil {
		d.cfg.ClipboardImages = *req.ClipboardImages
	}
	if req.Notify != nil {
		d.cfg.Notify = *req.Notify
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		d.cfg.Name = strings.TrimSpace(*req.Name)
		d.me.Name = d.cfg.Name
	}
	if req.DownloadDir != nil && strings.TrimSpace(*req.DownloadDir) != "" {
		if dir := strings.TrimSpace(*req.DownloadDir); filepath.IsAbs(dir) {
			d.cfg.DownloadDir = dir
		}
	}
	err := d.cfg.save()
	d.mu.Unlock()
	if err != nil {
		fail(w, 500, err)
		return
	}
	if req.Name != nil {
		go d.sendBeacon(nil, false, false) // let peers see the new name right away
	}
	respond(w, map[string]any{"ok": true})
}

// POST /api/reveal {id}: show a received item in the file manager; an
// empty id opens the download folder.
func (d *Daemon) hReveal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	_ = decode(r, &req)
	var err error
	if target := d.revealTarget(req.ID); target != "" {
		err = revealPath(target)
	} else {
		dir := d.downloadDir()
		if err = mkdirAll(dir); err == nil {
			err = openFolder(dir)
		}
	}
	if err != nil {
		log.Printf("打开文件管理器失败: %v", err)
		fail(w, 500, err)
		return
	}
	respond(w, map[string]any{"ok": true})
}
