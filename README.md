# Ferry

English | [中文](README.zh-CN.md)

LAN clipboard sync and file transfer between Windows, macOS and Linux. The goal is to feel like Universal Clipboard plus AirDrop between an iPhone and a Mac.

- **Automatic clipboard sync.** Copy text or an image (screenshots included) on one computer and paste it on another. Content that password managers mark as secret is never synced, and neither are files copied in a file manager.
- **File transfer.** Drag files or folders onto a device card in the web UI to send them. You can also use "Send to → Ferry" in the Windows context menu, the Ferry icon in the macOS Dock, or a Nautilus script on Ubuntu. Devices in the same pairing group accept files automatically, and received files land in `Downloads/Ferry`.
- **Zero-config discovery.** Devices on the same LAN appear on their own. No IP addresses to type.
- **One file, no dependencies.** Each platform gets a single executable of about 7 MB. On Linux, clipboard sync needs `xclip`.
- **Encrypted.** All devices share a 12-character pairing code. Discovery broadcasts and every transfer are encrypted and authenticated with AES-256-GCM keys derived from that code. A device without the code can neither see you nor connect to you.

## Quick start

Download the right executable for each computer from the [latest release](https://github.com/Iverson0630/ferry/releases/latest).

| System | File |
|---|---|
| Windows | `ferry-windows-x64.exe` |
| Mac (Apple Silicon) | `ferry-mac-apple-silicon` |
| Mac (Intel) | `ferry-mac-intel` |
| Ubuntu / Linux | `ferry-linux-x64` |

**First computer.** Run the program. Press Enter to keep the default name, and press Enter again at the pairing-code prompt to create a new code such as `7K3F-9QXM-2HPD`. When asked about starting at login, press Enter for yes.

**Other computers.** Run the program and type the code from the first computer. Case and dashes do not matter.

The computers find each other within a few seconds. Your browser opens the UI at `http://127.0.0.1:47824/`. Later you can reopen it by running `ferry` or from the Start menu or app launcher.

### Platform notes

**Windows**
- Double-click `ferry-windows-x64.exe`. If SmartScreen appears, choose "More info → Run anyway".
- Installation shows one UAC prompt to add a firewall rule. Declining is fine. Windows will then ask the first time Ferry uses the network, and you can allow it there.
- After installation the program lives in `%LOCALAPPDATA%\Programs\Ferry\` and is on your user PATH.

**macOS**
```bash
chmod +x ferry-mac-apple-silicon
xattr -d com.apple.quarantine ferry-mac-apple-silicon 2>/dev/null   # only needed if downloaded with a browser
./ferry-mac-apple-silicon
```
- Installation creates a small app at `~/Applications/Ferry.app`. Drag it into the Dock. Drop files on the Dock icon to send them, or click it to open the UI.
- On macOS 15 and later, if no devices show up, allow ferry under System Settings → Privacy & Security → Local Network.
- The first time a file arrives, or when you send files from Desktop or Documents, macOS may ask whether "ferry" can access that folder. Allow it. If you clicked "Don't Allow", turn it back on under System Settings → Privacy & Security → Files and Folders.

**Ubuntu**
```bash
sudo apt install xclip          # required for clipboard sync (also used under GNOME on Wayland)
chmod +x ferry-linux-x64 && ./ferry-linux-x64
```
- After installation, search for Ferry in the app launcher. In Nautilus, right-click files and choose "Scripts → 用 Ferry 发送" (Send with Ferry).
- If ufw is enabled, run `sudo ufw allow 47823`.

## Command line

```
ferry                          first run starts pairing; afterwards starts the service and opens the UI
ferry send [--to DEVICE] PATH...   send files or folders, with a progress bar
ferry open [PATH...]           open the UI; with paths, pick a device and send them
ferry clip [TEXT]              push text to the other devices' clipboards (reads stdin without TEXT)
ferry status                   show this device and the devices online
ferry code                     print the pairing code
ferry setup [CODE] [--name NAME]   re-pair or rename this device
ferry install / uninstall      start at login and context-menu integration
ferry stop                     stop the background service
```

Examples are `ferry send --to mac ~/Desktop/report.pdf` and `git diff | ferry clip`. The value of `--to` can be the first few letters of a device name.

When only one device is online, the context menu and the Dock icon send straight to it, the way AirDrop does when only one contact is nearby. With several devices online, a device picker opens in the browser.

## How it works

| Part | Implementation |
|---|---|
| Discovery | UDP beacons to every interface's broadcast address every 3 seconds (port 47823), with an immediate unicast reply when a new device appears |
| Transfer | TCP port 47823. Each connection derives fresh keys from two random nonces and the pairing code, then uses framed AES-GCM |
| Clipboard | Windows calls the Win32 API directly and watches `GetClipboardSequenceNumber`. macOS runs a resident JXA process that watches `NSPasteboard.changeCount`. Linux uses xclip, with wl-clipboard and xsel as fallbacks |
| UI | A built-in web page that listens only on `127.0.0.1:47824`. The API requires a custom header and checks the Host header, so other web pages cannot call it |

The config file is `~/.config/ferry/config.json` on Linux, `~/Library/Application Support/ferry/config.json` on macOS, and `%AppData%\ferry\config.json` on Windows. The log `ferry.log` sits in the same folder.

```jsonc
{
  "name": "My laptop",
  "code": "7K3F-9QXM-2HPD",
  "download_dir": "/home/me/Downloads/Ferry",
  "clipboard_sync": true,      // automatic clipboard sync (toggle at the top right of the UI)
  "clipboard_images": true,    // also sync images
  "notify": true,              // system notification when files arrive
  "peers": []                  // on networks that block broadcast, list peer IPs, e.g. ["192.168.1.23"]
}
```

## Troubleshooting

**Devices cannot see each other**
1. Check that both computers show the same pairing code (`ferry code`).
2. Check that they are on the same LAN and not on a guest network or one with client isolation. Many campus and corporate networks block traffic between devices.
3. Check that the firewall allows TCP and UDP on port 47823.
4. If the network blocks broadcast but devices can still reach each other directly, add the other computer's IP to `peers` in the config and run `ferry stop && ferry open`.

**Clipboard does not sync**
- Run `ferry status` to see the clipboard state. On Linux it tells you when xclip is missing.
- Check the "Clipboard sync" toggle at the top right of the UI.
- Text over 16 MB and images over 40 MB are not synced.

## Building from source

You need Go 1.22 or newer. The code does not use cgo, so any OS can cross-compile every platform.

```bash
./build.sh            # writes to dist/
go test ./...
```

## Known limitations

- IPv4 LANs only.
- "Copy file" in Finder or Explorer is not synced. Use drag and drop or the context menu to send files.
- Transfer history and clipboard history are kept in memory and cleared on restart.
- The UI and command-line messages are in Chinese.

## License

[MIT](LICENSE)
