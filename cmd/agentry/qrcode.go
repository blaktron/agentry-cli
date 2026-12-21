package main

import (
	"fmt"
	"strings"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
)

// qrQuiet is the blank border, in modules, around a printed code: scanners
// need it to find the code's edge.
const qrQuiet = 2

// renderQR draws text as a QR code for a terminal: two rows of modules to a
// line, in black on white whatever the terminal's own colours, so a phone's
// camera reads it on a dark theme as on a light one.
func renderQR(text string) (string, error) {
	code, err := qr.Encode(text, qr.M, qr.Auto)
	if err != nil {
		return "", fmt.Errorf("draw the code: %w", err)
	}
	b := code.Bounds()
	w, h := b.Dx(), b.Dy()
	dark := func(x, y int) bool {
		x, y = x-qrQuiet, y-qrQuiet
		if x < 0 || y < 0 || x >= w || y >= h {
			return false
		}
		return qrDark(code, b.Min.X+x, b.Min.Y+y)
	}
	var sb strings.Builder
	for y := 0; y < h+2*qrQuiet; y += 2 {
		sb.WriteString("\x1b[30;47m")
		for x := 0; x < w+2*qrQuiet; x++ {
			top, bottom := dark(x, y), dark(x, y+1)
			switch {
			case top && bottom:
				sb.WriteString("█")
			case top:
				sb.WriteString("▀")
			case bottom:
				sb.WriteString("▄")
			default:
				sb.WriteByte(' ')
			}
		}
		sb.WriteString("\x1b[0m\n")
	}
	return sb.String(), nil
}

// qrDark says the module at x, y is dark.
func qrDark(code barcode.Barcode, x, y int) bool {
	r, _, _, _ := code.At(x, y).RGBA()
	return r < 0x8000
}
