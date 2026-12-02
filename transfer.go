package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Msg is the single JSON envelope used by every request and response.
type Msg struct {
	Type   string `json:"type,omitempty"` // ping | clip | files | file | end
	Kind   string `json:"kind,omitempty"` // text | image
	Size   int64  `json:"size,omitempty"`
	Count  int    `json:"count,omitempty"`
	Total  int64  `json:"total,omitempty"`
	Title  string `json:"title,omitempty"`
	Path   string `json:"path,omitempty"`
	Dir    bool   `json:"dir,omitempty"`
	Exec   bool   `json:"exec,omitempty"`
	MTime  int64  `json:"mtime,omitempty"`
	Manual bool   `json:"manual,omitempty"`
	OK     bool   `json:"ok,omitempty"`
	Error  string `json:"error,omitempty"`
}

const (
	maxClipText  = 16 << 20
	maxClipImage = 40 << 20
)

// idleConn turns every Read/Write into a bounded wait so a vanished peer
// cannot hang a transfer forever.
type idleConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

func (c *idleConn) Write(p []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}

func (d *Daemon) startTCP() error {
	ln, err := net.Listen("tcp4", ":"+strconv.Itoa(d.cfg.Port))
	if err != nil {
		return err
	}
	d.tcp = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				time.Sleep(100 * time.Millisecond)
				continue
			}
			go d.handleConn(c)
		}
	}()
	return nil
}

func (d *Daemon) handleConn(raw net.Conn) {
	defer raw.Close()
	conn := &idleConn{Conn: raw, timeout: 30 * time.Second}
	sc, peer, err := serverHandshake(conn, d.keys, d.hello())
	if err != nil {
		if errors.Is(err, errAuth) {
			log.Printf("拒绝来自 %s 的连接: 配对码不一致", raw.RemoteAddr())
		}
		return
	}
	if peer.ID == d.cfg.DeviceID {
		return
	}
	if ta, ok := raw.RemoteAddr().(*net.TCPAddr); ok {
		d.touchPeer(peer.ID, peer.Name, peer.OS, ta.IP.String(), peer.Port)
	}
	var m Msg
	if err := readJSON(sc, &m); err != nil {
		return
	}
	switch m.Type {
	case "ping":
		_ = writeJSON(sc, Msg{OK: true})
	case "clip":
		d.recvClip(sc, peer, m)
	case "files":
		d.recvFiles(sc, peer, m)
	default:
		_ = writeJSON(sc, Msg{Error: "unknown request " + m.Type})
	}
}

func (d *Daemon) dial(p Peer) (*SecureConn, net.Conn, error) {
	raw, err := net.DialTimeout("tcp4", net.JoinHostPort(p.Addr, strconv.Itoa(p.Port)), 4*time.Second)
	if err != nil {
		return nil, nil, fmt.Errorf("连接 %s 失败: %w", p.Name, err)
	}
	conn := &idleConn{Conn: raw, timeout: 30 * time.Second}
	sc, _, err := clientHandshake(conn, d.keys, d.hello())
	if err != nil {
		raw.Close()
		return nil, nil, fmt.Errorf("与 %s 握手失败: %w", p.Name, err)
	}
	return sc, raw, nil
}

// ---- clipboard ----

func (d *Daemon) sendClip(p Peer, cd *ClipData, manual bool) error {
	sc, raw, err := d.dial(p)
	if err != nil {
		return err
	}
	defer raw.Close()
	if err := writeJSON(sc, Msg{Type: "clip", Kind: cd.Kind, Size: int64(len(cd.Data)), Manual: manual}); err != nil {
		return err
	}
	if _, err := sc.Write(cd.Data); err != nil {
		return err
	}
	var r Msg
	if err := readJSON(sc, &r); err != nil {
		return err
	}
	if !r.OK {
		return errors.New(r.Error)
	}
	return nil
}

// pushClip sends cd to every online peer (or only to peer id `only`) in
// parallel and reports how many accepted it.
func (d *Daemon) pushClip(cd *ClipData, manual bool, only string) (ok, total int) {
	var targets []Peer
	for _, p := range d.onlinePeers() {
		if only == "" || p.ID == only {
			targets = append(targets, p)
		}
	}
	var wg sync.WaitGroup
	var n atomic.Int32
	for _, p := range targets {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			if err := d.sendClip(p, cd, manual); err != nil {
				log.Printf("剪贴板发送到 %s 失败: %v", p.Name, err)
				return
			}
			n.Add(1)
		}(p)
	}
	wg.Wait()
	return int(n.Load()), len(targets)
}

func (d *Daemon) recvClip(sc *SecureConn, peer *Hello, m Msg) {
	limit := int64(maxClipText)
	if m.Kind == "image" {
		limit = maxClipImage
	}
	if (m.Kind != "text" && m.Kind != "image") || m.Size < 0 || m.Size > limit {
		_ = writeJSON(sc, Msg{Error: "不支持的剪贴板内容或内容过大"})
		return
	}
	data := make([]byte, m.Size)
	if _, err := io.ReadFull(sc, data); err != nil {
		return
	}
	_ = writeJSON(sc, Msg{OK: true})

	cd := &ClipData{Kind: m.Kind, Data: data}
	cfg := d.settings()
	want := m.Manual || (cfg.ClipboardSync && (m.Kind == "text" || cfg.ClipboardImages))
	note := ""
	switch {
	case d.clip == nil:
		note = "本机剪贴板不可用，可在此复制"
	case !want:
		note = "自动同步已关闭，点“复制”使用"
	default:
		if err := d.clip.applyRemote(cd); err != nil {
			log.Printf("写入剪贴板失败: %v", err)
			note = "写入剪贴板失败: " + err.Error()
		} else {
			note = "已写入本机剪贴板"
		}
	}
	d.addClip(peer.Name, false, cd, note)
	log.Printf("收到来自 %s 的剪贴板 (%s, %d 字节)", peer.Name, m.Kind, m.Size)
}

// ---- files ----

type sendItem struct {
	rel   string // slash-separated path inside the batch, starting with the top-level name
	size  int64
	dir   bool
	exec  bool
	mtime int64
	abs   string // local file to read; empty when the bytes come from a stream
}

func collectItems(paths []string) (items []sendItem, total int64, title string, err error) {
	var tops []string
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, 0, "", err
		}
		fi, err := os.Stat(abs)
		if err != nil {
			return nil, 0, "", fmt.Errorf("无法读取 %s: %w", p, explainPerm(err))
		}
		base := filepath.Base(abs)
		if base == string(filepath.Separator) || base == "." || strings.HasSuffix(base, ":\\") {
			return nil, 0, "", fmt.Errorf("不能发送整个磁盘: %s", p)
		}
		tops = append(tops, base)
		if !fi.IsDir() {
			items = append(items, sendItem{rel: base, size: fi.Size(), exec: fi.Mode()&0o111 != 0, mtime: fi.ModTime().Unix(), abs: abs})
			total += fi.Size()
			continue
		}
		err = filepath.WalkDir(abs, func(path string, de fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(abs, path)
			relSlash := base
			if rel != "." {
				relSlash = base + "/" + filepath.ToSlash(rel)
			}
			if de.IsDir() {
				items = append(items, sendItem{rel: relSlash, dir: true})
				return nil
			}
			if !de.Type().IsRegular() || de.Name() == ".DS_Store" {
				return nil // skip symlinks, sockets and Finder metadata
			}
			info, err := de.Info()
			if err != nil {
				return err
			}
			items = append(items, sendItem{rel: relSlash, size: info.Size(), exec: info.Mode()&0o111 != 0, mtime: info.ModTime().Unix(), abs: path})
			total += info.Size()
			return nil
		})
		if err != nil {
			return nil, 0, "", fmt.Errorf("读取文件夹 %s 失败: %w", p, explainPerm(err))
		}
	}
	if len(items) == 0 {
		return nil, 0, "", errors.New("没有可发送的文件")
	}
	return items, total, batchTitle(tops), nil
}

// explainPerm adds a hint for macOS privacy protection (TCC), which keeps a
// background program out of Downloads, Desktop and Documents until allowed.
func explainPerm(err error) error {
	if err != nil && runtime.GOOS == "darwin" && errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w（macOS 隐私保护：到 系统设置 → 隐私与安全性 → 文件和文件夹 中允许 ferry 访问该文件夹）", err)
	}
	return err
}

func batchTitle(tops []string) string {
	switch len(tops) {
	case 0:
		return "文件"
	case 1:
		return tops[0]
	}
	return fmt.Sprintf("%s 等 %d 项", tops[0], len(tops))
}

func countFiles(items []sendItem) int {
	n := 0
	for _, it := range items {
		if !it.dir {
			n++
		}
	}
	return n
}

type progressReader struct {
	r io.Reader
	t *Transfer
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.t.done.Add(int64(n))
	return n, err
}

// startSend runs a transfer in the background and returns its record.
func (d *Daemon) startSend(p Peer, items []sendItem, total int64, title string, notifyDone bool) *Transfer {
	t := d.newTransfer("send", p.Name, title, countFiles(items), total)
	go func() {
		err := d.sendItems(p, items, nil, t)
		if notifyDone && d.settings().Notify {
			if err != nil {
				notify("Ferry 发送失败", fmt.Sprintf("%s → %s: %v", title, p.Name, err), d.iconFile())
			} else {
				notify("Ferry 已发送", fmt.Sprintf("%s → %s", title, p.Name), d.iconFile())
			}
		}
	}()
	return t
}

// sendItems streams a batch to p. Items without a local path read their
// bytes, in order, from stream.
func (d *Daemon) sendItems(p Peer, items []sendItem, stream io.Reader, t *Transfer) (err error) {
	defer func() {
		d.finishTransfer(t, err, "")
		if err != nil {
			log.Printf("发送 %s 到 %s 失败: %v", t.Title, p.Name, err)
		} else {
			log.Printf("已发送 %s 到 %s (%d 字节)", t.Title, p.Name, t.Total)
		}
	}()
	sc, raw, err := d.dial(p)
	if err != nil {
		return err
	}
	defer raw.Close()
	if err = writeJSON(sc, Msg{Type: "files", Count: t.Count, Total: t.Total, Title: t.Title}); err != nil {
		return err
	}
	var r Msg
	if err = readJSON(sc, &r); err != nil {
		return err
	}
	if !r.OK {
		return fmt.Errorf("对方拒绝: %s", r.Error)
	}
	buf := make([]byte, frameMax)
	for _, it := range items {
		if err = writeJSON(sc, Msg{Type: "file", Path: it.rel, Size: it.size, Dir: it.dir, Exec: it.exec, MTime: it.mtime}); err != nil {
			return err
		}
		if it.dir {
			continue
		}
		src := stream
		var f *os.File
		if it.abs != "" {
			if f, err = os.Open(it.abs); err != nil {
				return explainPerm(err)
			}
			src = f
		}
		var n int64
		n, err = io.CopyBuffer(sc, &progressReader{r: io.LimitReader(src, it.size), t: t}, buf)
		if f != nil {
			f.Close()
		}
		if err != nil {
			return err
		}
		if n != it.size {
			return fmt.Errorf("%s 读取不完整（文件在发送中被修改或上传中断）", it.rel)
		}
	}
	if err = writeJSON(sc, Msg{Type: "end"}); err != nil {
		return err
	}
	if err = readJSON(sc, &r); err != nil {
		return err
	}
	if !r.OK {
		return errors.New(r.Error)
	}
	return nil
}

func (d *Daemon) recvFiles(sc *SecureConn, peer *Hello, m Msg) {
	dl := d.downloadDir()
	if err := os.MkdirAll(dl, 0o755); err != nil {
		_ = writeJSON(sc, Msg{Error: "对方无法创建下载目录: " + explainPerm(err).Error()})
		return
	}
	title := m.Title
	if title == "" {
		title = fmt.Sprintf("%d 个文件", m.Count)
	}
	t := d.newTransfer("recv", peer.Name, title, m.Count, m.Total)
	if err := writeJSON(sc, Msg{OK: true}); err != nil {
		d.finishTransfer(t, err, "")
		return
	}
	log.Printf("开始接收来自 %s 的 %s (%d 字节)", peer.Name, title, m.Total)

	tops := map[string]string{} // top-level name sent → name used on disk
	taken := map[string]bool{}
	first, part := "", ""
	fail := func(err error) {
		err = explainPerm(err)
		if part != "" {
			os.Remove(part)
		}
		d.finishTransfer(t, err, "")
		log.Printf("接收 %s 失败: %v", title, err)
		if d.settings().Notify {
			notify("Ferry 接收失败", fmt.Sprintf("来自 %s 的 %s: %v", peer.Name, title, err), d.iconFile())
		}
	}
	buf := make([]byte, frameMax)
	for {
		var h Msg
		if err := readJSON(sc, &h); err != nil {
			fail(fmt.Errorf("连接中断: %w", err))
			return
		}
		if h.Type == "end" {
			break
		}
		parts, err := sanitizeRelPath(h.Path)
		if err != nil || h.Type != "file" || h.Size < 0 {
			fail(fmt.Errorf("收到非法文件条目 %q", h.Path))
			return
		}
		top, ok := tops[parts[0]]
		if !ok {
			top = uniqueName(dl, parts[0], taken)
			taken[strings.ToLower(top)] = true
			tops[parts[0]] = top
			if first == "" {
				first = filepath.Join(dl, top)
			}
		}
		dst := filepath.Join(append([]string{dl, top}, parts[1:]...)...)
		if h.Dir {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				fail(err)
				return
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			fail(err)
			return
		}
		part = dst + ".ferrypart"
		f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			part = ""
			fail(err)
			return
		}
		// struct{io.Writer} hides os.File.ReadFrom so our larger buffer is used.
		n, err := io.CopyBuffer(struct{ io.Writer }{f}, &progressReader{r: io.LimitReader(sc, h.Size), t: t}, buf)
		cerr := f.Close()
		if err == nil && n != h.Size {
			err = io.ErrUnexpectedEOF
		}
		if err == nil {
			err = cerr
		}
		if err != nil {
			fail(err)
			return
		}
		if _, err := os.Lstat(dst); err == nil { // e.g. names differing only in case on macOS/Windows
			dst = filepath.Join(filepath.Dir(dst), uniqueName(filepath.Dir(dst), filepath.Base(dst), nil))
		}
		if err := os.Rename(part, dst); err != nil {
			fail(err)
			return
		}
		part = ""
		if h.MTime > 0 {
			mt := time.Unix(h.MTime, 0)
			_ = os.Chtimes(dst, mt, mt)
		}
		if h.Exec && runtime.GOOS != "windows" {
			_ = os.Chmod(dst, 0o755)
		}
	}
	_ = writeJSON(sc, Msg{OK: true})
	d.finishTransfer(t, nil, first)
	log.Printf("已接收来自 %s 的 %s → %s", peer.Name, title, dl)
	if d.settings().Notify {
		notify("收到来自 "+peer.Name+" 的文件", title+"\n已保存到 "+dl, d.iconFile())
	}
}

// sanitizeRelPath splits a sender-supplied path into safe components. It
// rejects "..", and rewrites names that are invalid on the local OS.
func sanitizeRelPath(p string) ([]string, error) {
	p = strings.ReplaceAll(p, "\\", "/")
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." {
			continue
		}
		if s == ".." {
			return nil, errors.New("path escapes download dir")
		}
		out = append(out, sanitizeName(s))
	}
	if len(out) == 0 {
		return nil, errors.New("empty path")
	}
	return out, nil
}

var winReserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r == 0x7f:
			b.WriteRune('_')
		case runtime.GOOS == "windows" && strings.ContainsRune(`<>:"|?*`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	s = b.String()
	if runtime.GOOS == "windows" {
		s = strings.TrimRight(s, ". ")
		stem := strings.ToUpper(strings.SplitN(s, ".", 2)[0])
		if winReserved[stem] {
			s = "_" + s
		}
	}
	if s == "" || s == "." || s == ".." {
		s = "_"
	}
	return s
}

// uniqueName returns name, or "name (1).ext", "name (2).ext", ... so that
// nothing existing in dir is overwritten.
func uniqueName(dir, name string, taken map[string]bool) string {
	ext := filepath.Ext(name)
	if ext == name {
		ext = "" // dotfiles like ".bashrc"
	}
	base := strings.TrimSuffix(name, ext)
	cand := name
	for i := 1; ; i++ {
		_, err1 := os.Lstat(filepath.Join(dir, cand))
		_, err2 := os.Lstat(filepath.Join(dir, cand+".ferrypart"))
		if !taken[strings.ToLower(cand)] && os.IsNotExist(err1) && os.IsNotExist(err2) {
			return cand
		}
		cand = fmt.Sprintf("%s (%d)%s", base, i, ext)
	}
}
