# Ferry

[English](README.md) | 中文

Windows、macOS、Linux 之间的局域网剪贴板同步与文件互传，目标是接近 iPhone 和 Mac 之间“通用剪贴板 + AirDrop”的体验。

- **剪贴板自动同步**：在一台电脑上复制文本或图片（包括截图），另一台直接粘贴。密码管理器标记为机密的内容、在文件管理器里复制的文件不会同步。
- **文件互传**：把文件或文件夹拖到网页界面的设备卡片上即可发送。也可以用 Windows 右键“发送到 → Ferry”、Mac 的 Dock 图标，或 Ubuntu 文件管理器右键脚本。同一配对组的设备会自动接收，文件保存到 `下载/Ferry`。
- **零配置发现**：同一局域网内的设备自动出现，不用输入 IP。
- **单文件、无依赖**：每个平台一个约 7 MB 的可执行文件。Linux 上需要 `xclip` 才能同步剪贴板。
- **加密**：所有设备共享一个 12 位配对码。设备发现广播和所有传输都用由配对码派生的 AES-256-GCM 密钥加密并认证，不知道配对码的设备看不到你，也连不上你。

## 快速开始

从 [最新 Release](https://github.com/Iverson0630/ferry/releases/latest) 下载对应平台的程序，拷到各台电脑：

| 系统 | 文件 |
|---|---|
| Windows | `ferry-windows-x64.exe` |
| Mac (M 系列芯片) | `ferry-mac-apple-silicon` |
| Mac (Intel) | `ferry-mac-intel` |
| Ubuntu / Linux | `ferry-linux-x64` |

**第一台电脑**：运行程序，名称直接回车，配对码也直接回车，会生成一个新配对码，例如 `7K3F-9QXM-2HPD`。问是否开机自启时回车选“是”。

**其他电脑**：运行程序，输入上面的配对码。大小写、横线都无所谓。

之后两台电脑会在几秒内互相出现。浏览器会自动打开界面 `http://127.0.0.1:47824/`，以后随时可以运行 `ferry` 或从开始菜单、应用菜单打开它。

### 各平台注意事项

**Windows**
- 双击 `ferry-windows-x64.exe` 即可。如果出现 SmartScreen 提示，点“更多信息 → 仍要运行”。
- 安装时会弹一次 UAC，用来添加防火墙放行规则。拒绝也可以，之后 Windows 防火墙询问时勾选“允许”即可。
- 安装后程序位于 `%LOCALAPPDATA%\Programs\Ferry\`，并已加入用户 PATH。

**macOS**
```bash
chmod +x ferry-mac-apple-silicon
xattr -d com.apple.quarantine ferry-mac-apple-silicon 2>/dev/null   # 从浏览器下载的才需要
./ferry-mac-apple-silicon
```
- 安装后会在 `~/Applications/Ferry.app` 生成一个小应用。把它拖进 Dock，把文件拖到 Dock 图标上就能发送，点击图标打开界面。
- macOS 15 及以上版本如果看不到其他设备，到“系统设置 → 隐私与安全性 → 本地网络”里允许 ferry。
- 第一次收到文件，或者从“桌面”“文稿”发送文件时，macOS 可能会询问是否允许“ferry”访问该文件夹，请选择允许。如果之前点了“不允许”，到“系统设置 → 隐私与安全性 → 文件和文件夹”里重新打开。

**Ubuntu**
```bash
sudo apt install xclip          # 剪贴板同步需要它（GNOME Wayland 下同样用 xclip）
chmod +x ferry-linux-x64 && ./ferry-linux-x64
```
- 安装后可以在应用菜单里搜索 Ferry；在 Nautilus 里右键文件，选“脚本 → 用 Ferry 发送”。
- 如果启用了 ufw：`sudo ufw allow 47823`

## 命令行

```
ferry                          首次运行进入配对向导；之后启动服务并打开界面
ferry send [--to 设备] 路径...  发送文件或文件夹（带进度条）
ferry open [路径...]            打开界面；带路径时弹出设备选择后发送
ferry clip [文本]               把文本推到其他设备的剪贴板（不带参数读标准输入）
ferry status                   查看本机和在线设备
ferry code                     显示配对码
ferry setup [配对码] [--name 名称]   重新配对或改名
ferry install / uninstall      开机自启与右键菜单集成
ferry stop                     停止后台服务
```

例子：`ferry send --to mac ~/Desktop/report.pdf`，`git diff | ferry clip`。`--to` 可以写设备名的开头几个字母。

发送时如果只有一台设备在线，右键菜单和 Dock 会直接发给它，就像 AirDrop 只有一个联系人在附近时那样。有多台在线时，会在浏览器里弹出设备选择。

## 工作方式

| 部分 | 实现 |
|---|---|
| 发现 | 每 3 秒向每个网卡的广播地址发送 UDP 信标（端口 47823），新设备上线时立即单播回复 |
| 传输 | TCP 47823。每个连接用两端随机数和配对码派生出独立密钥，再做分帧 AES-GCM |
| 剪贴板 | Windows 直接调用 Win32 API，用 `GetClipboardSequenceNumber` 监听变化。macOS 用常驻的 JXA 进程监听 `NSPasteboard.changeCount`。Linux 用 xclip（也支持 wl-clipboard、xsel） |
| 界面 | 内置网页，只监听 `127.0.0.1:47824`，API 需要自定义请求头并校验 Host，防止网页跨站调用 |

配置文件位于 Linux `~/.config/ferry/config.json`、macOS `~/Library/Application Support/ferry/config.json`、Windows `%AppData%\ferry\config.json`。日志 `ferry.log` 在同一目录。

```jsonc
{
  "name": "我的笔记本",
  "code": "7K3F-9QXM-2HPD",
  "download_dir": "/home/me/Downloads/Ferry",
  "clipboard_sync": true,      // 自动同步剪贴板（界面右上角开关）
  "clipboard_images": true,    // 同步图片
  "notify": true,              // 收到文件时系统通知
  "peers": []                  // 广播被屏蔽的网络里手动填对方 IP，如 ["192.168.1.23"]
}
```

## 常见问题

**看不到对方**
1. 两台电脑的配对码是否一致（`ferry code`）。
2. 是否在同一局域网，有没有连着访客 Wi-Fi 或开了“AP 隔离”。不少校园网和公司网络会屏蔽设备之间的通信。
3. 防火墙是否放行了 TCP 和 UDP 的 47823 端口。
4. 如果网络屏蔽广播，但设备之间可以直接通信，在配置的 `peers` 里填对方 IP，然后运行 `ferry stop && ferry open`。

**剪贴板不同步**
- 运行 `ferry status` 查看剪贴板状态。Linux 上缺 xclip 时会直接提示。
- 检查界面右上角的“剪贴板同步”开关。
- 超过 16 MB 的文本和超过 40 MB 的图片不会同步。

## 从源码构建

需要 Go 1.22 及以上版本。代码不用 cgo，所以在任意系统上都能交叉编译出全部平台的版本：

```bash
./build.sh            # 输出到 dist/
go test ./...
```

## 已知限制

- 只支持 IPv4 局域网。
- 在 Finder 或资源管理器里“复制文件”不会同步；文件请用拖拽或右键发送。
- 传输记录和剪贴板历史只保存在内存里，重启后清空。

## 许可证

[MIT](LICENSE)
