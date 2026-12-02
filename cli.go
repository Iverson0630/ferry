package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ---- talking to the local daemon ----

type apiClient struct {
	base string
	hc   *http.Client
}

func newAPI(cfg *Config, timeout time.Duration) *apiClient {
	return &apiClient{base: fmt.Sprintf("http://127.0.0.1:%d", cfg.UIPort), hc: &http.Client{Timeout: timeout}}
}

func (a *apiClient) call(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Ferry", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func pingDaemon(cfg *Config) error {
	var r struct {
		App string `json:"app"`
	}
	if err := newAPI(cfg, 800*time.Millisecond).call("GET", "/api/ping", nil, &r); err != nil {
		return err
	}
	if r.App != "ferry" {
		return errors.New("端口被其他程序占用")
	}
	return nil
}

// ensureDaemon starts the background service if needed. It reports whether
// it had to start one (peers then need a moment to be discovered).
func ensureDaemon(cfg *Config) (started bool, err error) {
	if pingDaemon(cfg) == nil {
		return false, nil
	}
	exe, err := selfPath()
	if err != nil {
		return false, err
	}
	cmd := exec.Command(exe, "daemon")
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return false, err
	}
	_ = cmd.Process.Release()
	for i := 0; i < 60; i++ {
		time.Sleep(100 * time.Millisecond)
		if pingDaemon(cfg) == nil {
			return true, nil
		}
	}
	return true, fmt.Errorf("后台服务没有启动成功，请查看日志 %s", logPath())
}

func getState(cfg *Config) (*StateView, error) {
	var st StateView
	if err := newAPI(cfg, 5*time.Second).call("GET", "/api/state", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// waitPeers gives a freshly started daemon a moment to discover devices.
func waitPeers(cfg *Config, fresh bool) []Peer {
	deadline := time.Now()
	if fresh {
		deadline = deadline.Add(2500 * time.Millisecond)
	}
	for {
		st, err := getState(cfg)
		if err == nil {
			var on []Peer
			for _, p := range st.Peers {
				if p.Online {
					on = append(on, p)
				}
			}
			if len(on) > 0 || time.Now().After(deadline) {
				return on
			}
		} else if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func mustConfig() *Config {
	cfg, err := loadConfig()
	if err != nil {
		if os.IsNotExist(err) {
			die("尚未配对。请先运行 ferry（或 ferry setup）完成配对")
		}
		die("%v", err)
	}
	return cfg
}

func absPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		out = append(out, p)
	}
	return out
}

// ---- commands ----

func runDefault() {
	pauseOnExit = true
	cfg, err := loadConfig()
	if err == nil && pingDaemon(cfg) == nil {
		_ = openURL(uiURL(cfg))
		fmt.Println("Ferry 已在后台运行，已在浏览器中打开界面。")
		return
	}
	if err != nil && !os.IsNotExist(err) {
		die("%v", err)
	}
	if os.IsNotExist(err) {
		if !isTerminal(os.Stdin) {
			die("尚未配对。请在终端里运行: ferry setup")
		}
		cfg = interactiveSetup(nil, "")
		if askYesNo("设为开机自动启动，并添加右键菜单 / Dock / 应用菜单入口？", true) {
			if err := doInstall(cfg, false); err != nil {
				die("安装失败: %v", err)
			}
			_ = openURL(uiURL(cfg))
			pauseIfOwnConsole()
			return
		}
	}
	fmt.Printf("Ferry 正在运行（%s）。关闭此窗口即退出。界面: %s\n", cfg.Name, uiURL(cfg))
	runDaemon(cfg, true)
}

func askYesNo(q string, def bool) bool {
	hint := "[Y/n]"
	if !def {
		hint = "[y/N]"
	}
	fmt.Printf("%s %s ", q, hint)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "":
		return def
	case "y", "yes", "是", "好":
		return true
	}
	return false
}

func interactiveSetup(existing *Config, name string) *Config {
	cfg := existing
	if cfg == nil {
		cfg = newConfig()
	}
	in := bufio.NewReader(os.Stdin)
	fmt.Println("=== Ferry 配对 ===")
	if name == "" {
		fmt.Printf("本机名称 [%s]: ", cfg.Name)
		if line, _ := in.ReadString('\n'); strings.TrimSpace(line) != "" {
			cfg.Name = strings.TrimSpace(line)
		}
	} else {
		cfg.Name = name
	}
	fmt.Println()
	fmt.Println("如果另一台电脑已经在用 Ferry，请输入那台电脑显示的配对码（ferry code 可查看）。")
	fmt.Println("如果这是第一台，直接按回车，会生成一个新的配对码。")
	for {
		fmt.Print("配对码: ")
		line, err := in.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			if err != nil && existing == nil {
				die("没有读到输入")
			}
			cfg.Code = newCode()
			fmt.Printf("\n新的配对码: %s\n在其他电脑上运行 ferry 时输入它。\n\n", cfg.Code)
			break
		}
		if n := normalizeCode(line); len(n) == codeLen {
			cfg.Code = formatCode(n)
			fmt.Println("已加入配对组。")
			break
		}
		fmt.Println("配对码应为 12 位字母数字（例如 7K3F-9QXM-2HPD），请重新输入。")
	}
	if err := cfg.save(); err != nil {
		die("保存配置失败: %v", err)
	}
	fmt.Printf("配置已保存到 %s\n", configPath())
	return cfg
}

func cmdSetup(args []string) {
	var code, name string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--name" && i+1 < len(args):
			i++
			name = args[i]
		case strings.HasPrefix(a, "--name="):
			name = strings.TrimPrefix(a, "--name=")
		case a == "--new":
			code = "new"
		default:
			code = a
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		cfg = nil
		if b, rerr := os.ReadFile(configPath()); rerr == nil {
			// Keep device id and settings from a config whose only problem is the code.
			c := newConfig()
			if json.Unmarshal(b, c) == nil {
				cfg = c
			}
		}
	}
	wasRunning := cfg != nil && pingDaemon(cfg) == nil
	switch {
	case code == "" && name != "" && cfg != nil && len(normalizeCode(cfg.Code)) == codeLen:
		cfg.Name = name
	case code == "":
		cfg = interactiveSetup(cfg, name)
	default:
		if cfg == nil {
			cfg = newConfig()
		}
		if name != "" {
			cfg.Name = name
		}
		if code == "new" {
			cfg.Code = newCode()
		} else if n := normalizeCode(code); len(n) == codeLen {
			cfg.Code = formatCode(n)
		} else {
			die("配对码应为 12 位字母数字，例如 7K3F-9QXM-2HPD")
		}
	}
	if err := cfg.save(); err != nil {
		die("保存配置失败: %v", err)
	}
	fmt.Printf("本机名称: %s\n配对码:   %s\n", cfg.Name, cfg.Code)
	if wasRunning {
		_ = newAPI(cfg, 2*time.Second).call("POST", "/api/quit", nil, nil)
		waitDaemonGone(cfg)
		if _, err := ensureDaemon(cfg); err != nil {
			die("%v", err)
		}
		fmt.Println("后台服务已用新配置重启。")
	}
}

func waitDaemonGone(cfg *Config) {
	for i := 0; i < 40 && pingDaemon(cfg) == nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // let the process release its ports and executable
}

func cmdCode() {
	cfg := mustConfig()
	fmt.Println(formatCode(cfg.Code))
}

func cmdStop() {
	cfg := mustConfig()
	if pingDaemon(cfg) != nil {
		fmt.Println("Ferry 没有在运行。")
		return
	}
	if err := newAPI(cfg, 2*time.Second).call("POST", "/api/quit", nil, nil); err != nil {
		die("%v", err)
	}
	waitDaemonGone(cfg)
	fmt.Println("已停止。")
}

func cmdStatus() {
	cfg := mustConfig()
	if pingDaemon(cfg) != nil {
		fmt.Printf("本机: %s（后台服务未运行，运行 ferry 启动）\n配对码: %s\n", cfg.Name, formatCode(cfg.Code))
		return
	}
	st, err := getState(cfg)
	if err != nil {
		die("%v", err)
	}
	fmt.Printf("本机:     %s (%s)  ferry %s\n", st.Me.Name, osLabel(st.Me.OS), st.Version)
	fmt.Printf("配对码:   %s\n", st.Code)
	fmt.Printf("界面:     %s\n", uiURL(cfg))
	fmt.Printf("下载目录: %s\n", st.DownloadDir)
	switch {
	case st.ClipError != "":
		fmt.Printf("剪贴板:   不可用 —— %s\n", st.ClipError)
	case st.Settings.ClipboardSync:
		fmt.Printf("剪贴板:   自动同步已开启（%s）\n", st.Clipboard)
	default:
		fmt.Printf("剪贴板:   自动同步已关闭\n")
	}
	fmt.Println()
	if len(st.Peers) == 0 {
		fmt.Println("还没有发现其他设备。在另一台电脑上运行 ferry 并输入上面的配对码。")
		return
	}
	fmt.Println("设备:")
	for _, p := range st.Peers {
		state := "离线"
		if p.Online {
			state = "在线"
		}
		fmt.Printf("  %-4s %-24s %-8s %s\n", state, p.Name, osLabel(p.OS), p.Addr)
	}
}

func osLabel(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	}
	return goos
}

func cmdClip(args []string) {
	text := strings.Join(args, " ")
	if text == "" {
		if isTerminal(os.Stdin) {
			fmt.Fprintln(os.Stderr, "输入要发送的文本，结束后按 Ctrl+D（Windows 上 Ctrl+Z 再回车）：")
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			die("%v", err)
		}
		text = string(b)
	}
	if text == "" {
		die("没有要发送的文本")
	}
	cfg := mustConfig()
	fresh, err := ensureDaemon(cfg)
	if err != nil {
		die("%v", err)
	}
	waitPeers(cfg, fresh)
	var r struct {
		Sent  int `json:"sent"`
		Total int `json:"total"`
	}
	if err := newAPI(cfg, 30*time.Second).call("POST", "/api/text", map[string]string{"text": text}, &r); err != nil {
		die("%v", err)
	}
	fmt.Printf("已发送到 %d 台设备的剪贴板。\n", r.Sent)
}

func cmdOpen(args []string) {
	cfg := mustConfig()
	fresh, err := ensureDaemon(cfg)
	if err != nil {
		die("%v", err)
	}
	if len(args) == 0 {
		_ = openURL(uiURL(cfg))
		return
	}
	waitPeers(cfg, fresh)
	var r struct {
		Sent  bool   `json:"sent"`
		Peer  string `json:"peer"`
		Stage string `json:"stage"`
	}
	if err := newAPI(cfg, 30*time.Second).call("POST", "/api/stage", map[string]any{"paths": absPaths(args)}, &r); err != nil {
		notifyWait("Ferry 无法发送", err.Error(), "") // the only feedback from a context menu or the Dock
		die("%v", err)
	}
	if r.Sent {
		fmt.Printf("正在发送到 %s，完成后会有通知。\n", r.Peer)
		return
	}
	_ = openURL(uiURL(cfg) + "#stage=" + r.Stage)
}

func cmdSend(args []string) {
	var to string
	var paths []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case (a == "--to" || a == "-t") && i+1 < len(args):
			i++
			to = args[i]
		case strings.HasPrefix(a, "--to="):
			to = strings.TrimPrefix(a, "--to=")
		default:
			paths = append(paths, a)
		}
	}
	if len(paths) == 0 {
		die("用法: ferry send [--to 设备] 文件或文件夹...")
	}
	cfg := mustConfig()
	fresh, err := ensureDaemon(cfg)
	if err != nil {
		die("%v", err)
	}
	online := waitPeers(cfg, fresh)
	if len(online) == 0 {
		die("没有在线设备。确认另一台电脑运行着 ferry，并且两台使用同一个配对码、在同一局域网。")
	}
	target := to
	if target == "" && len(online) > 1 {
		if !isTerminal(os.Stdin) {
			die("有多台在线设备，请用 --to 指定目标")
		}
		fmt.Println("发送到哪台设备？")
		for i, p := range online {
			fmt.Printf("  %d) %s  (%s, %s)\n", i+1, p.Name, osLabel(p.OS), p.Addr)
		}
		fmt.Print("编号: ")
		line, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
		if rerr != nil && strings.TrimSpace(line) == "" {
			die("没有读到输入，请用 --to 指定目标设备")
		}
		n, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || n < 1 || n > len(online) {
			die("无效的选择")
		}
		target = online[n-1].ID
	}
	var r struct {
		ID   string `json:"id"`
		Peer string `json:"peer"`
	}
	api := newAPI(cfg, 30*time.Second)
	if err := api.call("POST", "/api/send", map[string]any{"to": target, "paths": absPaths(paths)}, &r); err != nil {
		die("%v", err)
	}
	fmt.Printf("发送到 %s\n", r.Peer)
	start := time.Now()
	for {
		time.Sleep(200 * time.Millisecond)
		st, err := getState(cfg)
		if err != nil {
			die("与后台服务的连接中断: %v", err)
		}
		var t *TransferView
		for i := range st.Transfers {
			if st.Transfers[i].ID == r.ID {
				t = &st.Transfers[i]
			}
		}
		if t == nil {
			die("找不到传输记录")
		}
		printProgress(t, time.Since(start))
		switch t.Status {
		case "done":
			fmt.Printf("\n完成: %s（%s，用时 %.1f 秒）\n", t.Title, humanSize(t.Total), time.Since(start).Seconds())
			return
		case "failed":
			fmt.Println()
			die("发送失败: %s", t.Error)
		}
	}
}

func printProgress(t *TransferView, elapsed time.Duration) {
	const width = 28
	frac := 1.0
	if t.Total > 0 {
		frac = float64(t.Done) / float64(t.Total)
	}
	filled := int(frac * width)
	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	speed := ""
	if s := elapsed.Seconds(); s > 0.3 {
		speed = humanSize(int64(float64(t.Done)/s)) + "/s"
	}
	fmt.Printf("\r  %s %5.1f%%  %s / %s  %s   ", bar, frac*100, humanSize(t.Done), humanSize(t.Total), speed)
}

func humanSize(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 {
			if u == "B" {
				return fmt.Sprintf("%d %s", n, u)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%.1f TB", f)
}
