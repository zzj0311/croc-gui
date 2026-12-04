//go:build desktop

package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"runtime"
)

func trayIcon() []byte {
	const pixels = 32
	img := image.NewNRGBA(image.Rect(0, 0, pixels, pixels))
	accent := color.NRGBA{R: 181, G: 222, B: 112, A: 255}
	ink := color.NRGBA{R: 24, G: 39, B: 32, A: 255}
	for y := 2; y < 30; y++ {
		for x := 2; x < 30; x++ {
			dx, dy := max(6-x, x-25, 0), max(6-y, y-25, 0)
			if dx*dx+dy*dy <= 16 {
				img.SetNRGBA(x, y, accent)
			}
			if (y >= 10 && y <= 12 && x >= 7 && x <= 22) ||
				(x >= 18 && x <= 23 && (x+y == 34 || x-y == 11 || x+y == 33 || x-y == 12)) ||
				(y >= 19 && y <= 21 && x >= 9 && x <= 24) ||
				(x >= 8 && x <= 13 && (x+y == 28 || y-x == 12 || x+y == 29 || y-x == 13)) {
				img.SetNRGBA(x, y, ink)
			}
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	if runtime.GOOS != "windows" {
		return buf.Bytes()
	}
	icon := make([]byte, 22, 22+buf.Len())
	binary.LittleEndian.PutUint16(icon[2:], 1)
	binary.LittleEndian.PutUint16(icon[4:], 1)
	icon[6], icon[7] = pixels, pixels
	binary.LittleEndian.PutUint16(icon[10:], 1)
	binary.LittleEndian.PutUint16(icon[12:], 32)
	binary.LittleEndian.PutUint32(icon[14:], uint32(buf.Len()))
	binary.LittleEndian.PutUint32(icon[18:], 22)
	return append(icon, buf.Bytes()...)
}
