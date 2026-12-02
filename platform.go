package main

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
)

// notify shows a desktop notification without blocking the caller.
func notify(title, body, iconPath string) { go notifyWait(title, body, iconPath) }

// notifyWait shows a notification and returns once it has been handed to the
// OS. Use it right before exiting, or the process may be gone first.
func notifyWait(title, body, iconPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		if !hasExe("notify-send") {
			return
		}
		args := []string{"-a", "Ferry"}
		if iconPath != "" {
			args = append(args, "-i", iconPath)
		}
		cmd = exec.CommandContext(ctx, "notify-send", append(args, title, body)...)
	case "darwin":
		cmd = exec.CommandContext(ctx, "osascript",
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run", title, body)
	case "windows":
		// Title and body come from peers (device and file names), so they are
		// passed through the environment and never spliced into the script.
		script := `[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null
$t = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
$n = $t.GetElementsByTagName('text')
$n.Item(0).AppendChild($t.CreateTextNode($env:FERRY_NOTIFY_TITLE)) | Out-Null
$n.Item(1).AppendChild($t.CreateTextNode($env:FERRY_NOTIFY_BODY)) | Out-Null
$toast = [Windows.UI.Notifications.ToastNotification]::new($t)
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe').Show($toast)`
		cmd = powershell(ctx, script)
		cmd.Env = append(os.Environ(), "FERRY_NOTIFY_TITLE="+title, "FERRY_NOTIFY_BODY="+body)
	default:
		return
	}
	hideWindow(cmd)
	_ = cmd.Run()
}

func openURL(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	// No hideWindow here: rundll32 passes its show flag on to the browser,
	// which would then start with an invisible window.
	return cmd.Start()
}

func hasExe(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// powershell runs a script via -EncodedCommand, which sidesteps every
// quoting problem (paths with spaces, Chinese text, quotes).
func powershell(ctx context.Context, script string) *exec.Cmd {
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	enc := base64.StdEncoding.EncodeToString(b)
	return exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", enc)
}

// psQuote makes a PowerShell single-quoted string. PowerShell also treats
// the typographic quotes ‘ ’ ‚ ‛ as single quotes (macOS names such as
// "Jane’s MacBook" contain them), so those are doubled as well.
func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\'', '\u2018', '\u2019', '\u201A', '\u201B':
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	b.WriteByte('\'')
	return b.String()
}

func selfPath() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p, nil
}
