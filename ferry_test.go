package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"testing"
)

func TestPBKDF2Vectors(t *testing.T) {
	// RFC 7914 §11 / widely published PBKDF2-HMAC-SHA256 vectors.
	cases := []struct {
		iter int
		want string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), c.iter, 32))
		if got != c.want {
			t.Errorf("iter=%d: got %s want %s", c.iter, got, c.want)
		}
	}
}

func TestHKDFVector(t *testing.T) {
	// RFC 5869 test case 1.
	ikm := bytes.Repeat([]byte{0x0b}, 22)
	salt, _ := hex.DecodeString("000102030405060708090a0b0c")
	info, _ := hex.DecodeString("f0f1f2f3f4f5f6f7f8f9")
	got := hex.EncodeToString(hkdfSHA256(ikm, salt, string(info), 42))
	want := "3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865"
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

func TestCodeNormalize(t *testing.T) {
	c := newCode()
	if len(normalizeCode(c)) != codeLen {
		t.Fatalf("bad code %q", c)
	}
	if normalizeCode("7k3f 9qxm-2hpd") != "7K3F9QXM2HPD" {
		t.Fatal("case/separators not normalised")
	}
	if normalizeCode("O0I1L") != "00111" {
		t.Fatal("look-alike letters not mapped")
	}
}

func pipeHandshake(t *testing.T, kc, ks *Keys) (*SecureConn, *SecureConn, error, error) {
	a, b := net.Pipe()
	type res struct {
		sc  *SecureConn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		sc, _, err := serverHandshake(b, ks, Hello{ID: "srv"})
		if err != nil {
			b.Close()
		}
		ch <- res{sc, err}
	}()
	cs, _, cerr := clientHandshake(a, kc, Hello{ID: "cli"})
	if cerr != nil {
		a.Close()
	}
	r := <-ch
	return cs, r.sc, cerr, r.err
}

func TestSecureConnRoundTrip(t *testing.T) {
	k := deriveKeys("AAAA-BBBB-CCCC")
	cs, ss, cerr, serr := pipeHandshake(t, k, k)
	if cerr != nil || serr != nil {
		t.Fatalf("handshake: %v / %v", cerr, serr)
	}
	payload := make([]byte, 3*frameMax+12345)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	go func() {
		writeJSON(cs, Msg{Type: "files", Size: int64(len(payload))})
		cs.Write(payload)
	}()
	var m Msg
	if err := readJSON(ss, &m); err != nil || m.Type != "files" {
		t.Fatalf("readJSON: %v %+v", err, m)
	}
	got := make([]byte, m.Size)
	if _, err := io.ReadFull(ss, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}

func TestHandshakeWrongCode(t *testing.T) {
	_, _, cerr, serr := pipeHandshake(t, deriveKeys("AAAA-BBBB-CCCC"), deriveKeys("AAAA-BBBB-CCCD"))
	if cerr == nil || serr == nil {
		t.Fatalf("expected failure, got %v / %v", cerr, serr)
	}
}

func TestBeacon(t *testing.T) {
	k := deriveKeys("AAAA-BBBB-CCCC")
	pkt := k.sealBeacon(&Beacon{ID: "x", Name: "电脑", Port: 1})
	b, err := k.openBeacon(pkt)
	if err != nil || b.Name != "电脑" {
		t.Fatalf("open: %v %+v", err, b)
	}
	if bytes.Contains(pkt, []byte("x\"")) {
		t.Fatal("beacon is not encrypted")
	}
	if _, err := deriveKeys("ZZZZ-BBBB-CCCC").openBeacon(pkt); err == nil {
		t.Fatal("foreign group could read beacon")
	}
}

func testImage(w, h int, alpha bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if alpha {
				a = uint8(x * 255 / w)
			}
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 3), uint8(y * 5), uint8(x + y), a})
		}
	}
	return img
}

func TestDIBRoundTrip(t *testing.T) {
	src := testImage(37, 21, false) // odd width exercises row padding
	var buf bytes.Buffer
	png.Encode(&buf, src)
	dib, err := pngToDIB(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	out, err := dibToPNG(dib)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	for y := 0; y < 21; y++ {
		for x := 0; x < 37; x++ {
			r1, g1, b1, _ := src.At(x, y).RGBA()
			r2, g2, b2, _ := img.At(x, y).RGBA()
			if r1>>8 != r2>>8 || g1>>8 != g2>>8 || b1>>8 != b2>>8 {
				t.Fatalf("pixel %d,%d differs", x, y)
			}
		}
	}
}

func TestDIBV5TopDownAlpha(t *testing.T) {
	w, h := 4, 3
	hdr := 124
	b := make([]byte, hdr+w*h*4)
	put := func(o int, v uint32) { binary.LittleEndian.PutUint32(b[o:], v) }
	put(0, uint32(hdr))
	put(4, uint32(w))
	put(8, uint32(int32(-h))) // top-down
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 32)
	put(16, 3) // BI_BITFIELDS
	put(40, 0x00FF0000)
	put(44, 0x0000FF00)
	put(48, 0x000000FF)
	put(52, 0xFF000000)
	for i := 0; i < w*h; i++ {
		p := b[hdr+i*4:]
		p[0], p[1], p[2], p[3] = 10, 20, 30, uint8(i*20) // B G R A
	}
	out, err := dibToPNG(b)
	if err != nil {
		t.Fatal(err)
	}
	img, _ := png.Decode(bytes.NewReader(out))
	c := color.NRGBAModel.Convert(img.At(1, 0)).(color.NRGBA)
	if c.R != 30 || c.G != 20 || c.B != 10 || c.A != 20 {
		t.Fatalf("got %+v", c)
	}
	c = color.NRGBAModel.Convert(img.At(0, 2)).(color.NRGBA)
	if c.A != 160 {
		t.Fatalf("top-down order wrong: %+v", c)
	}
}

func TestTrimPNG(t *testing.T) {
	var buf bytes.Buffer
	png.Encode(&buf, testImage(3, 3, true))
	padded := append(append([]byte{}, buf.Bytes()...), 0, 0, 0, 0, 0)
	if !bytes.Equal(trimPNG(padded), buf.Bytes()) {
		t.Fatal("trailing padding not removed")
	}
	if trimPNG([]byte("not a png")) != nil {
		t.Fatal("accepted non-PNG")
	}
}

func TestSanitize(t *testing.T) {
	if _, err := sanitizeRelPath("../../etc/passwd"); err == nil {
		t.Fatal("accepted ..")
	}
	if _, err := sanitizeRelPath("a/../../b"); err == nil {
		t.Fatal("accepted nested ..")
	}
	p, err := sanitizeRelPath("/abs/./dir\\sub/file.txt")
	if err != nil || len(p) != 4 || p[0] != "abs" || p[3] != "file.txt" {
		t.Fatalf("got %v %v", p, err)
	}
	if s := sanitizeName("a\x00b\nc"); s != "a_b_c" {
		t.Fatalf("control chars kept: %q", s)
	}
}

func TestUniqueName(t *testing.T) {
	dir := t.TempDir()
	if n := uniqueName(dir, "a.txt", nil); n != "a.txt" {
		t.Fatal(n)
	}
	writeFile(dir+"/a.txt", []byte("x"), 0o644)
	if n := uniqueName(dir, "a.txt", nil); n != "a (1).txt" {
		t.Fatal(n)
	}
	if n := uniqueName(dir, ".bashrc", map[string]bool{".bashrc": true}); n != ".bashrc (1)" {
		t.Fatal(n)
	}
}

func TestPSQuote(t *testing.T) {
	cases := map[string]string{
		"plain":          "'plain'",
		"it's":           "'it''s'",
		"Jane’s MacBook": "'Jane’’s MacBook'",
		"x’); calc; (‘":  "'x’’); calc; (‘‘'",
	}
	for in, want := range cases {
		if got := psQuote(in); got != want {
			t.Errorf("psQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
