// Ferry: LAN clipboard sync and file transfer for Windows, macOS and Linux.
package main

import (
	"fmt"
	"log"
	"os"
)

const (
	appVersion    = "0.1.0"
	defaultPort   = 47823 // TCP (transfers) and UDP (discovery)
	defaultUIPort = 47824 // local web UI, bound to 127.0.0.1 only
)

const usageText = `Ferry —— 局域网剪贴板同步与文件互传 (Windows / macOS / Linux)

用法:
  ferry                          首次运行进入配对向导；之后启动服务并打开界面
  ferry send [--to 设备] 路径...  发送文件或文件夹（命令行带进度条）
  ferry open [路径...]            打开界面；带路径时弹出设备选择后发送
  ferry clip [文本]               把文本推到其他设备的剪贴板（不带参数则读标准输入）
  ferry status                   查看本机和在线设备
  ferry code                     显示配对码（在新设备上输入它）
  ferry setup [配对码] [--name 名称]   重新配对或改名
  ferry install [--no-firewall]  开机自启 + 右键菜单 / Dock / 应用菜单集成
  ferry uninstall                取消开机自启和集成（保留配置）
  ferry stop                     停止后台服务
  ferry daemon                   在前台运行服务（自启动用）
`

func main() {
	log.SetFlags(log.LstdFlags)
	args := os.Args[1:]
	if len(args) == 0 {
		runDefault()
		return
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "daemon":
		cmdDaemon()
	case "setup", "pair":
		cmdSetup(rest)
	case "send":
		cmdSend(rest)
	case "open":
		cmdOpen(rest)
	case "clip", "text":
		cmdClip(rest)
	case "status", "ls", "list":
		cmdStatus()
	case "code":
		cmdCode()
	case "install":
		cmdInstall(rest)
	case "uninstall":
		cmdUninstall()
	case "stop", "quit":
		cmdStop()
	case "version", "-v", "--version":
		fmt.Println("ferry", appVersion)
	case "help", "-h", "--help", "/?":
		fmt.Print(usageText)
	default:
		// Files dropped onto the executable arrive as plain arguments.
		if _, err := os.Stat(cmd); err == nil {
			cmdOpen(args)
			return
		}
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", cmd)
		fmt.Print(usageText)
		os.Exit(2)
	}
}

// pauseOnExit is set by the flows a user starts by double-clicking the
// executable, so an error stays readable instead of the window vanishing.
// Background and context-menu runs use hidden windows and must never wait.
var pauseOnExit bool

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "错误: "+format+"\n", a...)
	pauseIfOwnConsole()
	os.Exit(1)
}
