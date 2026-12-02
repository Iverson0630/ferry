package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const macLabel = "local.ferry"

func installedBinPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Ferry", "ferry.exe")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "ferry")
}

func cmdInstall(args []string) {
	pauseOnExit = true
	noFirewall := false
	for _, a := range args {
		if a == "--no-firewall" {
			noFirewall = true
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		if !os.IsNotExist(err) {
			die("%v", err)
		}
		if !isTerminal(os.Stdin) {
			die("尚未配对，请先运行 ferry setup")
		}
		cfg = interactiveSetup(nil, "")
	}
	if err := doInstall(cfg, noFirewall); err != nil {
		die("%v", err)
	}
	pauseIfOwnConsole()
}

func doInstall(cfg *Config, noFirewall bool) error {
	self, err := selfPath()
	if err != nil {
		return err
	}
	bin := installedBinPath()
	if pingDaemon(cfg) == nil { // it may be running from the file we are about to replace
		_ = newAPI(cfg, 2*time.Second).call("POST", "/api/quit", nil, nil)
		waitDaemonGone(cfg)
	}
	if !samePath(self, bin) {
		if err := copyFile(self, bin); err != nil {
			return fmt.Errorf("复制程序到 %s 失败: %w", bin, err)
		}
	}
	fmt.Printf("程序位置: %s\n", bin)

	var notes []string
	switch runtime.GOOS {
	case "linux":
		notes, err = installLinux(bin)
	case "darwin":
		notes, err = installMac(bin)
	case "windows":
		notes, err = installWindows(bin, noFirewall)
	default:
		err = errors.New("不支持的系统: " + runtime.GOOS)
	}
	if err != nil {
		return err
	}
	if runtime.GOOS != "darwin" { // launchd already started it on macOS
		cmd := exec.Command(bin, "daemon")
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("启动后台服务失败: %w", err)
		}
		_ = cmd.Process.Release()
	}
	ok := false
	for i := 0; i < 50 && !ok; i++ {
		time.Sleep(100 * time.Millisecond)
		ok = pingDaemon(cfg) == nil
	}
	fmt.Println()
	fmt.Println("安装完成:")
	for _, n := range notes {
		fmt.Println("  · " + n)
	}
	if ok {
		fmt.Printf("  · 后台服务已启动，界面: %s\n", uiURL(cfg))
	} else {
		fmt.Printf("  · 后台服务似乎没有启动，日志: %s\n", logPath())
	}
	fmt.Printf("\n配对码: %s（在其他电脑上运行 ferry 时输入）\n", formatCode(cfg.Code))
	return nil
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return false
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ra, rb)
	}
	return ra == rb
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func mkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }

func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}

// ---- Linux (GNOME, KDE, XFCE...) ----

func linuxPaths() (autostart, app, icon, script string) {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "autostart", "ferry.desktop"),
		filepath.Join(home, ".local", "share", "applications", "ferry.desktop"),
		filepath.Join(home, ".local", "share", "icons", "ferry.png"),
		filepath.Join(home, ".local", "share", "nautilus", "scripts", "用 Ferry 发送")
}

// Earlier versions installed a themed SVG icon here.
func linuxOldIcon() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "icons", "hicolor", "scalable", "apps", "ferry.svg")
}

// desktopQuote quotes an argument for the Exec= key of a .desktop file.
func desktopQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", "$", `\\$`)
	return `"` + r.Replace(s) + `"`
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func installLinux(bin string) ([]string, error) {
	autostart, app, icon, script := linuxPaths()
	q := desktopQuote(bin)
	// An absolute icon path always works; a themed name ("Icon=ferry") is not
	// found by GNOME when ~/.local/share/icons/hicolor has no index.theme.
	_ = os.Remove(linuxOldIcon())
	files := []struct {
		path string
		data string
		mode os.FileMode
	}{
		{autostart, "[Desktop Entry]\nType=Application\nName=Ferry\nComment=局域网剪贴板同步与文件互传\nExec=" + q + " daemon\nIcon=" + icon + "\nTerminal=false\nNoDisplay=true\nX-GNOME-Autostart-enabled=true\n", 0o644},
		{app, "[Desktop Entry]\nType=Application\nName=Ferry\nGenericName=局域网传输\nComment=剪贴板同步、拖拽发送文件\nExec=" + q + " open %F\nIcon=" + icon + "\nTerminal=false\nCategories=Network;FileTransfer;\nKeywords=airdrop;share;clipboard;传输;剪贴板;\nStartupNotify=false\n", 0o644},
		{icon, string(iconPNG), 0o644},
		{script, "#!/bin/sh\n# Nautilus: 右键 → 脚本 → 用 Ferry 发送\nexec " + shQuote(bin) + " open \"$@\"\n", 0o755},
	}
	for _, f := range files {
		if err := writeFile(f.path, []byte(f.data), f.mode); err != nil {
			return nil, err
		}
	}
	notes := []string{
		"登录后自动在后台运行",
		"应用菜单里搜索 Ferry 可打开界面；也可以把文件拖到 Dock 上的 Ferry 图标",
		"文件管理器 (Nautilus) 右键 → 脚本 → 用 Ferry 发送",
	}
	if !inPath(filepath.Dir(bin)) {
		notes = append(notes, "命令行: "+filepath.Dir(bin)+" 不在 PATH 中，重新登录后通常会自动加入")
	}
	if _, err := newPlatformClipboard(); err != nil {
		notes = append(notes, "剪贴板同步暂不可用: "+err.Error()+"（装好后运行 ferry stop && ferry open）")
	}
	return notes, nil
}

func inPath(dir string) bool {
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if samePath(p, dir) {
			return true
		}
	}
	return false
}

// ---- macOS ----

func macPaths() (plist, app string) {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", macLabel+".plist"),
		filepath.Join(home, "Applications", "Ferry.app")
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func appleScriptString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func installMac(bin string) ([]string, error) {
	plist, app := macPaths()
	home, _ := os.UserHomeDir()
	logFile := filepath.Join(home, "Library", "Logs", "ferry.log")
	pl := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + macLabel + `</string>
	<key>ProgramArguments</key>
	<array><string>` + xmlEscape(bin) + `</string><string>daemon</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>ProcessType</key><string>Interactive</string>
	<key>EnvironmentVariables</key><dict><key>LANG</key><string>en_US.UTF-8</string></dict>
	<key>StandardOutPath</key><string>` + xmlEscape(logFile) + `</string>
	<key>StandardErrorPath</key><string>` + xmlEscape(logFile) + `</string>
</dict>
</plist>
`
	if err := writeFile(plist, []byte(pl), 0o644); err != nil {
		return nil, err
	}
	uid := strconv.Itoa(os.Getuid())
	_ = exec.Command("launchctl", "bootout", "gui/"+uid+"/"+macLabel).Run()
	// Right after bootout, bootstrap can fail with "Input/output error"
	// until launchd has finished removing the old job, so retry briefly.
	var err error
	for i := 0; i < 8; i++ {
		if err = exec.Command("launchctl", "bootstrap", "gui/"+uid, plist).Run(); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		if err2 := exec.Command("launchctl", "load", "-w", plist).Run(); err2 != nil {
			return nil, fmt.Errorf("注册开机启动失败: %v / %v", err, err2)
		}
	}
	notes := []string{"登录后自动在后台运行（LaunchAgent " + macLabel + "）"}

	// A tiny AppleScript droplet: click it to open the UI, drop files on it to send.
	script := `on run
	do shell script quoted form of ` + appleScriptString(bin) + ` & " open > /dev/null 2>&1 &"
end run

on open theItems
	set cmd to quoted form of ` + appleScriptString(bin) + ` & " open"
	repeat with f in theItems
		set cmd to cmd & " " & quoted form of (POSIX path of f)
	end repeat
	do shell script cmd & " > /dev/null 2>&1 &"
end open
`
	tmp, err := os.MkdirTemp("", "ferry-install")
	if err == nil {
		defer os.RemoveAll(tmp)
		src := filepath.Join(tmp, "Ferry.applescript")
		_ = os.WriteFile(src, []byte(script), 0o644)
		_ = os.RemoveAll(app)
		_ = mkdirAll(filepath.Dir(app))
		if out, err := exec.Command("osacompile", "-o", app, src).CombinedOutput(); err != nil {
			notes = append(notes, "创建 Ferry.app 失败: "+strings.TrimSpace(string(out)))
		} else {
			icns := filepath.Join(app, "Contents", "Resources", "applet.icns")
			if err := writeICNS(icns); err == nil {
				// Changing a resource invalidates osacompile's ad-hoc signature; re-sign it.
				_ = exec.Command("codesign", "--force", "--deep", "--sign", "-", app).Run()
				_ = exec.Command("touch", app).Run()
			}
			notes = append(notes, "已创建 "+app+"：拖进 Dock，把文件拖到它上面即可发送，点击它打开界面")
		}
	}
	if !inPath(filepath.Dir(bin)) {
		notes = append(notes, "命令行: 把 "+filepath.Dir(bin)+` 加进 PATH，例如 echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc`)
	}
	return notes, nil
}

// writeICNS wraps the embedded 256 px PNG in a minimal .icns container.
func writeICNS(path string) error {
	n := 8 + 8 + len(iconPNG)
	b := make([]byte, 0, n)
	b = append(b, "icns"...)
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	b = append(b, "ic08"...) // 256x256 PNG
	b = binary.BigEndian.AppendUint32(b, uint32(8+len(iconPNG)))
	b = append(b, iconPNG...)
	return os.WriteFile(path, b, 0o644)
}

// ---- Windows ----

func winPaths() (startup, sendto, startMenu string) {
	appdata := os.Getenv("APPDATA")
	base := filepath.Join(appdata, "Microsoft", "Windows")
	return filepath.Join(base, "Start Menu", "Programs", "Startup", "Ferry.vbs"),
		filepath.Join(base, "SendTo", "Ferry.lnk"),
		filepath.Join(base, "Start Menu", "Programs", "Ferry.lnk")
}

// VBScript files are written as UTF-16LE with a BOM so that paths with
// Chinese characters survive regardless of the system code page.
func writeVBS(path, src string) error {
	u := utf16.Encode([]rune(strings.ReplaceAll(src, "\n", "\r\n")))
	b := []byte{0xFF, 0xFE}
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return writeFile(path, b, 0o644)
}

func vbsString(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func installWindows(bin string, noFirewall bool) ([]string, error) {
	startup, sendto, startMenu := winPaths()
	dir := filepath.Dir(bin)
	openVBS := filepath.Join(dir, "ferry-open.vbs")
	icon := filepath.Join(dir, "ferry.ico")

	// ferry-open.vbs runs `ferry.exe open <files>` without a console window.
	// The SendTo and Start Menu shortcuts point at it through wscript.exe;
	// a shortcut (unlike a .vbs dropped into SendTo) gets the full ~32K
	// command line for many selected files, and shows our icon.
	runner := "Set sh = CreateObject(\"WScript.Shell\")\n" +
		"cmd = " + vbsString(`"`+bin+`" open`) + "\n" +
		"For Each a In WScript.Arguments\n" +
		"  cmd = cmd & \" \"\"\" & a & \"\"\"\"\n" +
		"Next\n" +
		"sh.Run cmd, 0, False\n"
	if err := writeVBS(openVBS, runner); err != nil {
		return nil, err
	}
	if err := writeVBS(startup, "CreateObject(\"WScript.Shell\").Run "+vbsString(`"`+bin+`" daemon`)+", 0, False\n"); err != nil {
		return nil, err
	}
	_ = writeICO(icon)
	notes := []string{"登录后自动在后台运行（启动文件夹里的 Ferry.vbs）"}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The user PATH is read and written through the registry API so that a
	// REG_EXPAND_SZ value (with %USERPROFILE% and the like) stays unexpanded.
	script := `$ErrorActionPreference = 'Stop'
$ws = New-Object -ComObject WScript.Shell
function New-FerryLink($path) {
  $s = $ws.CreateShortcut($path)
  $s.TargetPath = "$env:SystemRoot\System32\wscript.exe"
  $s.Arguments = ` + psQuote(`"`+openVBS+`"`) + `
  $s.IconLocation = ` + psQuote(icon) + `
  $s.Description = 'Ferry 局域网剪贴板同步与文件互传'
  $s.Save()
}
New-FerryLink ` + psQuote(startMenu) + `
New-FerryLink ` + psQuote(sendto) + `
$d = ` + psQuote(dir) + `
$p = (Get-Item 'HKCU:\Environment').GetValue('Path', '', 'DoNotExpandEnvironmentNames')
if ((($p -split ';') | ForEach-Object { $_.TrimEnd('\') }) -notcontains $d.TrimEnd('\')) {
  $new = ($p.TrimEnd(';') + ';' + $d).TrimStart(';')
  [Microsoft.Win32.Registry]::SetValue('HKEY_CURRENT_USER\Environment', 'Path', $new, [Microsoft.Win32.RegistryValueKind]::ExpandString)
  [Environment]::SetEnvironmentVariable('FERRY_PATH_REFRESH', '1', 'User')  # broadcasts WM_SETTINGCHANGE
  [Environment]::SetEnvironmentVariable('FERRY_PATH_REFRESH', $null, 'User')
}`
	cmd := powershell(ctx, script)
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		notes = append(notes, "创建快捷方式或修改 PATH 失败: "+strings.TrimSpace(string(out)))
		// Fall back to a script in SendTo, which works for a moderate number of files.
		if writeVBS(strings.TrimSuffix(sendto, ".lnk")+".vbs", runner) == nil {
			notes = append(notes, "资源管理器右键 → 发送到 → Ferry")
		}
	} else {
		notes = append(notes, "资源管理器右键 → 发送到 → Ferry", "开始菜单里搜索 Ferry 打开界面",
			"已把 "+dir+" 加入用户 PATH（新开的终端里可直接用 ferry 命令）")
	}

	if !noFirewall {
		fmt.Println("正在请求管理员权限以添加防火墙放行规则（UAC 弹窗）。拒绝也可以，之后在 Windows 首次询问时勾选“允许”即可。")
		inner := `$ErrorActionPreference = 'Stop'
Remove-NetFirewallRule -DisplayName 'Ferry' -ErrorAction SilentlyContinue
Get-NetFirewallApplicationFilter -Program ` + psQuote(bin) + ` -ErrorAction SilentlyContinue | Get-NetFirewallRule | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName 'Ferry' -Direction Inbound -Action Allow -Program ` + psQuote(bin) + ` -Profile Any | Out-Null`
		fwCtx, fwCancel := context.WithTimeout(context.Background(), 5*time.Minute) // the UAC prompt may sit there a while
		defer fwCancel()
		innerCmd := powershell(fwCtx, inner)
		outer := `$p = Start-Process powershell -Verb RunAs -Wait -PassThru -WindowStyle Hidden -ArgumentList ` +
			psQuote(strings.Join(innerCmd.Args[1:], " ")) + `
exit $p.ExitCode`
		fw := powershell(fwCtx, outer)
		hideWindow(fw)
		if err := fw.Run(); err != nil {
			notes = append(notes, "防火墙规则未添加（已取消或失败）。如果其他设备连不上，请在 Windows 防火墙里允许 ferry.exe")
		} else {
			notes = append(notes, "已添加 Windows 防火墙放行规则")
		}
	}
	return notes, nil
}

// writeICO wraps the embedded 256 px PNG in a single-image .ico (Vista+).
func writeICO(path string) error {
	b := make([]byte, 0, 22+len(iconPNG))
	b = binary.LittleEndian.AppendUint16(b, 0) // reserved
	b = binary.LittleEndian.AppendUint16(b, 1) // icon
	b = binary.LittleEndian.AppendUint16(b, 1) // one image
	b = append(b, 0, 0, 0, 0)                  // 256x256, no palette, reserved
	b = binary.LittleEndian.AppendUint16(b, 1) // planes
	b = binary.LittleEndian.AppendUint16(b, 32)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(iconPNG)))
	b = binary.LittleEndian.AppendUint32(b, 22)
	b = append(b, iconPNG...)
	return writeFile(path, b, 0o644)
}

// ---- uninstall ----

func cmdUninstall() {
	if cfg, err := loadConfig(); err == nil && pingDaemon(cfg) == nil {
		_ = newAPI(cfg, 2*time.Second).call("POST", "/api/quit", nil, nil)
		waitDaemonGone(cfg)
	}
	var removed []string
	rm := func(p string) {
		if _, err := os.Lstat(p); err == nil {
			if os.RemoveAll(p) == nil {
				removed = append(removed, p)
			}
		}
	}
	switch runtime.GOOS {
	case "linux":
		a, b, c, d := linuxPaths()
		for _, p := range []string{a, b, c, d, linuxOldIcon()} {
			rm(p)
		}
	case "darwin":
		plist, app := macPaths()
		_ = exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+macLabel).Run()
		rm(plist)
		rm(app)
	case "windows":
		a, b, c := winPaths()
		for _, p := range []string{a, b, c, strings.TrimSuffix(b, ".lnk") + ".vbs"} {
			rm(p)
		}
	}
	fmt.Println("已停止后台服务并移除开机启动和右键菜单集成。")
	for _, p := range removed {
		fmt.Println("  - " + p)
	}
	fmt.Printf("保留了程序 %s 和配置 %s，不需要的话可以手动删除。\n", installedBinPath(), configDir())
	if runtime.GOOS == "windows" {
		fmt.Println("防火墙规则“Ferry”需要在管理员 PowerShell 中删除: Remove-NetFirewallRule -DisplayName Ferry")
	}
}
