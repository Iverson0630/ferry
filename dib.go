package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/draw"
	"image/png"
)

// Windows clipboard images are usually device-independent bitmaps (CF_DIB).
// These helpers convert between DIB and PNG. They are platform-neutral so
// they can be tested anywhere.

func trimPNG(b []byte) []byte {
	if !bytes.HasPrefix(b, pngMagic) {
		return nil
	}
	if i := bytes.LastIndex(b, []byte("IEND")); i > 0 && i+8 <= len(b) {
		return b[:i+8] // GlobalSize may round the allocation up
	}
	return b
}

func dibToPNG(b []byte) ([]byte, error) {
	if len(b) < 40 {
		return nil, errors.New("dib too short")
	}
	le32 := func(o int) uint32 { return binary.LittleEndian.Uint32(b[o:]) }
	hdrSize := int(le32(0))
	w := int(int32(le32(4)))
	h := int(int32(le32(8)))
	bpp := int(binary.LittleEndian.Uint16(b[14:]))
	comp := le32(16)
	if hdrSize < 40 || hdrSize > len(b) || w <= 0 || h == 0 || w > 1<<15 {
		return nil, errors.New("bad dib header")
	}
	topDown := h < 0
	if topDown {
		h = -h
	}
	if h > 1<<15 {
		return nil, errors.New("bad dib height")
	}
	if bpp != 24 && bpp != 32 {
		return nil, errors.New("unsupported dib depth")
	}
	const biRGB, biBitfields = 0, 3
	off := hdrSize
	useAlpha := false
	switch comp {
	case biRGB:
	case biBitfields:
		if bpp != 32 || len(b) < 52 {
			return nil, errors.New("unsupported bitfields")
		}
		r, g, bl := le32(40), le32(44), le32(48)
		if r != 0x00FF0000 || g != 0x0000FF00 || bl != 0x000000FF {
			return nil, errors.New("unsupported channel masks")
		}
		if hdrSize == 40 {
			off += 12 // masks follow a plain BITMAPINFOHEADER
		} else if hdrSize >= 56 && le32(52) == 0xFF000000 {
			useAlpha = true // V4/V5 header with a real alpha mask
		}
	default:
		return nil, errors.New("compressed dib not supported")
	}
	if clr := int(le32(32)); clr > 0 && clr < 1<<16 {
		off += clr * 4 // optional colour table, unused at these depths
	}
	stride := ((w*bpp + 31) / 32) * 4
	if off+stride*h > len(b) {
		return nil, errors.New("dib truncated")
	}
	px := bpp / 8
	if useAlpha { // all-zero alpha means the producer did not fill it in
		useAlpha = false
		for y := 0; y < h && !useAlpha; y++ {
			row := b[off+y*stride:]
			for x := 0; x < w; x++ {
				if row[x*4+3] != 0 {
					useAlpha = true
					break
				}
			}
		}
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sy := h - 1 - y
		if topDown {
			sy = y
		}
		src := b[off+sy*stride:]
		dst := img.Pix[y*img.Stride:]
		for x := 0; x < w; x++ {
			s := src[x*px:]
			dst[x*4], dst[x*4+1], dst[x*4+2] = s[2], s[1], s[0]
			if useAlpha {
				dst[x*4+3] = s[3]
			} else {
				dst[x*4+3] = 255
			}
		}
	}
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// pngToDIB produces a bottom-up 24-bit DIB, compositing transparency onto
// white, which every Windows app understands.
func pngToDIB(data []byte) ([]byte, error) {
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	bnd := src.Bounds()
	w, h := bnd.Dx(), bnd.Dy()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), src, bnd.Min, draw.Src)
	stride := (w*3 + 3) &^ 3
	buf := make([]byte, 40+stride*h)
	put32 := func(o int, v uint32) { binary.LittleEndian.PutUint32(buf[o:], v) }
	put32(0, 40)
	put32(4, uint32(w))
	put32(8, uint32(h))
	binary.LittleEndian.PutUint16(buf[12:], 1)
	binary.LittleEndian.PutUint16(buf[14:], 24)
	put32(20, uint32(stride*h))
	put32(24, 2835) // 72 dpi
	put32(28, 2835)
	for y := 0; y < h; y++ {
		row := buf[40+(h-1-y)*stride:]
		p := img.Pix[y*img.Stride:]
		for x := 0; x < w; x++ {
			r, g, bl, a := uint32(p[x*4]), uint32(p[x*4+1]), uint32(p[x*4+2]), uint32(p[x*4+3])
			row[x*3] = byte((bl*a + 255*(255-a)) / 255)
			row[x*3+1] = byte((g*a + 255*(255-a)) / 255)
			row[x*3+2] = byte((r*a + 255*(255-a)) / 255)
		}
	}
	return buf, nil
}
