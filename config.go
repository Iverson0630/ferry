package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type Config struct {
	DeviceID        string   `json:"device_id"`
	Name            string   `json:"name"`
	Code            string   `json:"code"`
	Port            int      `json:"port"`
	UIPort          int      `json:"ui_port"`
	DownloadDir     string   `json:"download_dir"`
	ClipboardSync   bool     `json:"clipboard_sync"`
	ClipboardImages bool     `json:"clipboard_images"`
	Notify          bool     `json:"notify"`
	Peers           []string `json:"peers"` // extra addresses (host or host:port) for networks that block broadcast
}

// configDir is ~/.config/ferry on Linux, ~/Library/Application Support/ferry
// on macOS and %AppData%\ferry on Windows. FERRY_HOME overrides it.
func configDir() string {
	if d := os.Getenv("FERRY_HOME"); d != "" {
		return d
	}
	d, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, ".config")
	}
	return filepath.Join(d, "ferry")
}

func configPath() string { return filepath.Join(configDir(), "config.json") }
func logPath() string    { return filepath.Join(configDir(), "ferry.log") }

func defaultDeviceName() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("scutil", "--get", "ComputerName").Output(); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				return s
			}
		}
	}
	h, _ := os.Hostname()
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	if h == "" {
		h = runtime.GOOS
	}
	return h
}

func defaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "Ferry"
	}
	return filepath.Join(home, "Downloads", "Ferry")
}

func newConfig() *Config {
	return &Config{
		DeviceID:        randHex(8),
		Name:            defaultDeviceName(),
		Port:            defaultPort,
		UIPort:          defaultUIPort,
		DownloadDir:     defaultDownloadDir(),
		ClipboardSync:   true,
		ClipboardImages: true,
		Notify:          true,
		Peers:           []string{},
	}
}

func loadConfig() (*Config, error) {
	b, err := os.ReadFile(configPath())
	if err != nil {
		return nil, err
	}
	c := &Config{Port: defaultPort, UIPort: defaultUIPort, ClipboardSync: true, ClipboardImages: true, Notify: true}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("配置文件损坏 (%s): %w", configPath(), err)
	}
	dirty := false
	if c.DeviceID == "" {
		c.DeviceID = randHex(8)
		dirty = true
	}
	if c.Name == "" {
		c.Name = defaultDeviceName()
		dirty = true
	}
	if c.Port == 0 {
		c.Port = defaultPort
	}
	if c.UIPort == 0 {
		c.UIPort = defaultUIPort
	}
	if c.DownloadDir == "" {
		c.DownloadDir = defaultDownloadDir()
	}
	if strings.HasPrefix(c.DownloadDir, "~/") || strings.HasPrefix(c.DownloadDir, `~\`) {
		home, _ := os.UserHomeDir()
		c.DownloadDir = filepath.Join(home, c.DownloadDir[2:])
	}
	if c.Peers == nil {
		c.Peers = []string{}
	}
	if len(normalizeCode(c.Code)) != codeLen {
		return nil, fmt.Errorf("配置里没有有效的配对码，请运行 ferry setup")
	}
	if dirty {
		_ = c.save()
	}
	return c, nil
}

func (c *Config) save() error {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

// Pairing codes use Crockford's base32 alphabet (no I, L, O, U), 12 symbols = 60 bits.
const (
	codeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	codeLen      = 12
)

func newCode() string {
	b := make([]byte, codeLen)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	out := make([]byte, codeLen)
	for i := range b {
		out[i] = codeAlphabet[int(b[i])%len(codeAlphabet)] // 256 % 32 == 0, so this is uniform
	}
	return formatCode(string(out))
}

// normalizeCode makes typing forgiving: case, dashes and spaces are ignored,
// and the letters O / I / L are read as 0 / 1 / 1.
func normalizeCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch r {
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		if strings.ContainsRune(codeAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatCode(s string) string {
	n := normalizeCode(s)
	if len(n) != codeLen {
		return s
	}
	return n[:4] + "-" + n[4:8] + "-" + n[8:]
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
