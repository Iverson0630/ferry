package main

import (
	"errors"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Beacon struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	OS    string `json:"os"`
	Port  int    `json:"port"`
	Reply bool   `json:"reply,omitempty"`
	Bye   bool   `json:"bye,omitempty"`
}

type Peer struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	Addr     string `json:"addr"`
	Port     int    `json:"port"`
	Online   bool   `json:"online"`
	lastSeen time.Time
}

const (
	beaconInterval = 3 * time.Second
	peerTimeout    = 10 * time.Second
	peerForget     = time.Hour
)

func (d *Daemon) startDiscovery() error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: d.cfg.Port})
	if err != nil {
		return err
	}
	d.udp = conn
	go d.recvBeacons()
	go func() {
		// A few quick beacons at startup make discovery feel instant even if one packet is lost.
		for _, wait := range []time.Duration{0, 300 * time.Millisecond, time.Second} {
			time.Sleep(wait)
			d.sendBeacon(nil, false, false)
		}
		t := time.NewTicker(beaconInterval)
		defer t.Stop()
		for {
			select {
			case <-d.quit:
				return
			case <-t.C:
				d.sendBeacon(nil, false, false)
				d.forgetOldPeers()
			}
		}
	}()
	return nil
}

func (d *Daemon) beacon(reply, bye bool) *Beacon {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &Beacon{ID: d.me.ID, Name: d.me.Name, OS: d.me.OS, Port: d.me.Port, Reply: reply, Bye: bye}
}

// sendBeacon sends to the given targets, or (targets == nil) to every
// interface's broadcast address, configured static peers and known peers.
func (d *Daemon) sendBeacon(targets []*net.UDPAddr, reply, bye bool) {
	if targets == nil {
		targets = d.beaconTargets()
	}
	pkt := d.keys.sealBeacon(d.beacon(reply, bye))
	for _, t := range targets {
		_, _ = d.udp.WriteToUDP(pkt, t)
	}
}

func (d *Daemon) beaconTargets() []*net.UDPAddr {
	seen := map[string]bool{}
	var out []*net.UDPAddr
	add := func(ip net.IP, port int) {
		a := &net.UDPAddr{IP: ip, Port: port}
		if !seen[a.String()] {
			seen[a.String()] = true
			out = append(out, a)
		}
	}
	add(net.IPv4bcast, d.cfg.Port)
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagBroadcast == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			mask := ipn.Mask
			if len(mask) == net.IPv6len {
				mask = mask[12:]
			}
			if ip4 == nil || len(mask) != net.IPv4len {
				continue
			}
			b := make(net.IP, 4)
			for i := range b {
				b[i] = ip4[i] | ^mask[i]
			}
			add(b, d.cfg.Port)
		}
	}
	for _, p := range d.cfg.Peers {
		hp := strings.TrimSpace(p)
		if hp == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(hp); err != nil {
			hp = net.JoinHostPort(hp, strconv.Itoa(d.cfg.Port))
		}
		if ua, err := net.ResolveUDPAddr("udp4", hp); err == nil {
			add(ua.IP, ua.Port)
		}
	}
	d.mu.Lock()
	for _, p := range d.peers {
		if time.Since(p.lastSeen) < peerTimeout*3 {
			if ip := net.ParseIP(p.Addr); ip != nil {
				add(ip, d.cfg.Port)
			}
		}
	}
	d.mu.Unlock()
	return out
}

func (d *Daemon) recvBeacons() {
	buf := make([]byte, 4096)
	for {
		n, src, err := d.udp.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		b, err := d.keys.openBeacon(buf[:n])
		if err != nil || b.ID == d.cfg.DeviceID {
			continue
		}
		if b.Bye {
			d.markOffline(b.ID)
			continue
		}
		fresh := d.touchPeer(b.ID, b.Name, b.OS, src.IP.String(), b.Port)
		if fresh && !b.Reply {
			// Answer a newcomer directly so both sides see each other immediately.
			d.sendBeacon([]*net.UDPAddr{{IP: src.IP, Port: src.Port}}, true, false)
		}
	}
}

// touchPeer records that a peer is alive at addr. It reports whether the peer
// was previously unknown or offline.
func (d *Daemon) touchPeer(id, name, osName, addr string, port int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.peers[id]
	if !ok {
		p = &Peer{ID: id}
		d.peers[id] = p
	}
	fresh := !ok || time.Since(p.lastSeen) > peerTimeout
	if name != "" {
		p.Name = name
	}
	if osName != "" {
		p.OS = osName
	}
	if addr != "" {
		p.Addr = addr
	}
	if port > 0 {
		p.Port = port
	}
	p.lastSeen = time.Now()
	if fresh {
		log.Printf("设备上线: %s (%s, %s)", p.Name, p.OS, p.Addr)
	}
	return fresh
}

func (d *Daemon) markOffline(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, ok := d.peers[id]; ok && !p.lastSeen.IsZero() {
		p.lastSeen = time.Time{}
		log.Printf("设备离线: %s", p.Name)
	}
}

func (d *Daemon) forgetOldPeers() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, p := range d.peers {
		if time.Since(p.lastSeen) > peerForget {
			delete(d.peers, id)
		}
	}
}

func (d *Daemon) peerList() []Peer {
	d.mu.Lock()
	out := make([]Peer, 0, len(d.peers))
	for _, p := range d.peers {
		c := *p
		c.Online = time.Since(p.lastSeen) < peerTimeout
		out = append(out, c)
	}
	d.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func (d *Daemon) onlinePeers() []Peer {
	var out []Peer
	for _, p := range d.peerList() {
		if p.Online {
			out = append(out, p)
		}
	}
	return out
}

// findPeer resolves an online peer by id, exact name, or unique name prefix.
func (d *Daemon) findPeer(q string) (Peer, error) {
	online := d.onlinePeers()
	if len(online) == 0 {
		return Peer{}, errors.New("没有在线设备")
	}
	if q == "" {
		if len(online) == 1 {
			return online[0], nil
		}
		return Peer{}, errors.New("有多台在线设备，请指定发送目标")
	}
	lq := strings.ToLower(q)
	for _, p := range online {
		if p.ID == q || strings.ToLower(p.Name) == lq {
			return p, nil
		}
	}
	var hits []Peer
	for _, p := range online {
		if strings.HasPrefix(strings.ToLower(p.Name), lq) {
			hits = append(hits, p)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return Peer{}, errors.New("找不到在线设备: " + q)
}
