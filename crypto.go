package main

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

// Security model: every device in a group knows the pairing code. A master
// key is stretched from it with PBKDF2, discovery beacons are sealed with a
// key derived from the master key, and each TCP connection derives fresh
// per-direction AES-256-GCM keys from the master key and two random nonces.
// A peer that does not know the code can neither read beacons nor complete
// a handshake.

type Keys struct {
	master []byte
	beacon cipher.AEAD
}

func deriveKeys(code string) *Keys {
	master := pbkdf2SHA256([]byte(normalizeCode(code)), []byte("ferry/v1/pairing-code"), 150000, 32)
	return &Keys{
		master: master,
		beacon: newGCM(hkdfSHA256(master, nil, "ferry/v1/beacon", 32)),
	}
}

func newGCM(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return g
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// pbkdf2SHA256 and hkdfSHA256 are implemented here (instead of crypto/pbkdf2
// and crypto/hkdf) so the code also builds with the Go 1.22 that Ubuntu ships.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	dk := make([]byte, 0, blocks*hLen)
	u := make([]byte, hLen)
	var ctr [4]byte
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(ctr[:], uint32(block))
		prf.Write(ctr[:])
		dk = prf.Sum(dk)
		t := dk[len(dk)-hLen:]
		copy(u, t)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range u {
				t[i] ^= u[i]
			}
		}
	}
	return dk[:keyLen]
}

func hkdfSHA256(secret, salt []byte, info string, n int) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	ext := hmac.New(sha256.New, salt)
	ext.Write(secret)
	prk := ext.Sum(nil)
	var out, prev []byte
	for i := byte(1); len(out) < n; i++ {
		h := hmac.New(sha256.New, prk)
		h.Write(prev)
		h.Write([]byte(info))
		h.Write([]byte{i})
		prev = h.Sum(nil)
		out = append(out, prev...)
	}
	return out[:n]
}

// ---- discovery beacons ----

var beaconMagic = []byte("FRB1")

func (k *Keys) sealBeacon(b *Beacon) []byte {
	pt, _ := json.Marshal(b)
	nonce := randBytes(12)
	out := append(append([]byte{}, beaconMagic...), nonce...)
	return k.beacon.Seal(out, nonce, pt, beaconMagic)
}

func (k *Keys) openBeacon(pkt []byte) (*Beacon, error) {
	if len(pkt) < 4+12+16 || !bytes.Equal(pkt[:4], beaconMagic) {
		return nil, errors.New("not a ferry beacon")
	}
	pt, err := k.beacon.Open(nil, pkt[4:16], pkt[16:], beaconMagic)
	if err != nil {
		return nil, err
	}
	var b Beacon
	if err := json.Unmarshal(pt, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ---- encrypted stream ----

const frameMax = 256 << 10

var errAuth = errors.New("认证失败：两台设备的配对码不一致")

// SecureConn is a minimal authenticated-encryption layer over TCP. Each frame
// is [4-byte length][AES-GCM ciphertext]; nonces are per-direction counters,
// which is safe because every connection uses fresh keys.
type SecureConn struct {
	conn       net.Conn
	br         *bufio.Reader
	enc, dec   cipher.AEAD
	wseq, rseq uint64
	wbuf, rbuf []byte
	pending    []byte
}

func newSecureConn(conn net.Conn, br *bufio.Reader, master, nc, ns []byte, isClient bool) *SecureConn {
	salt := append(append([]byte{}, nc...), ns...)
	km := hkdfSHA256(master, salt, "ferry/v1/conn", 64)
	c2s, s2c := newGCM(km[:32]), newGCM(km[32:])
	s := &SecureConn{conn: conn, br: br, wbuf: make([]byte, 4+frameMax+16), rbuf: make([]byte, frameMax+16)}
	if isClient {
		s.enc, s.dec = c2s, s2c
	} else {
		s.enc, s.dec = s2c, c2s
	}
	return s
}

func (s *SecureConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > frameMax {
			chunk = chunk[:frameMax]
		}
		var nonce [12]byte
		binary.BigEndian.PutUint64(nonce[4:], s.wseq)
		s.wseq++
		ct := s.enc.Seal(s.wbuf[4:4], nonce[:], chunk, nil)
		binary.BigEndian.PutUint32(s.wbuf[:4], uint32(len(ct)))
		if _, err := s.conn.Write(s.wbuf[:4+len(ct)]); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

func (s *SecureConn) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n < 16 || n > frameMax+16 {
			return 0, errors.New("bad frame length")
		}
		buf := s.rbuf[:n]
		if _, err := io.ReadFull(s.br, buf); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		var nonce [12]byte
		binary.BigEndian.PutUint64(nonce[4:], s.rseq)
		s.rseq++
		pt, err := s.dec.Open(buf[:0], nonce[:], buf, nil)
		if err != nil {
			return 0, errAuth
		}
		s.pending = pt
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

type Hello struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OS      string `json:"os"`
	Port    int    `json:"port"`
	Version string `json:"version"`
}

var connMagic = []byte("FRC1")

func clientHandshake(conn net.Conn, k *Keys, me Hello) (*SecureConn, *Hello, error) {
	nc := randBytes(32)
	if _, err := conn.Write(append(append([]byte{}, connMagic...), nc...)); err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	ns := make([]byte, 32)
	if _, err := io.ReadFull(br, ns); err != nil {
		return nil, nil, err
	}
	sc := newSecureConn(conn, br, k.master, nc, ns, true)
	if err := writeJSON(sc, me); err != nil {
		return nil, nil, err
	}
	var peer Hello
	if err := readJSON(sc, &peer); err != nil {
		return nil, nil, errAuth // the server hangs up when it cannot decrypt our hello
	}
	return sc, &peer, nil
}

func serverHandshake(conn net.Conn, k *Keys, me Hello) (*SecureConn, *Hello, error) {
	br := bufio.NewReaderSize(conn, 64<<10)
	hdr := make([]byte, 4+32)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(hdr[:4], connMagic) {
		return nil, nil, errors.New("not a ferry client")
	}
	ns := randBytes(32)
	if _, err := conn.Write(ns); err != nil {
		return nil, nil, err
	}
	sc := newSecureConn(conn, br, k.master, hdr[4:], ns, false)
	var peer Hello
	if err := readJSON(sc, &peer); err != nil {
		return nil, nil, err
	}
	if err := writeJSON(sc, me); err != nil {
		return nil, nil, err
	}
	return sc, &peer, nil
}

// Messages on top of the secure stream are length-prefixed JSON; raw payload
// bytes (clipboard data, file contents) follow the message that announces them.
func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err = w.Write(buf)
	return err
}

func readJSON(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > 4<<20 {
		return fmt.Errorf("message too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
