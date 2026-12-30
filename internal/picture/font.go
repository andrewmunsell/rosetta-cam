package picture

import (
	"math"
	"strings"
)

// Each byte holds one column, least-significant bit at the top.
var glyph = map[byte][5]byte{
	' ': {},
	'A': {126, 9, 9, 9, 126}, 'B': {127, 73, 73, 73, 54},
	'C': {62, 65, 65, 65, 34}, 'D': {127, 65, 65, 65, 62},
	'E': {127, 73, 73, 73, 65}, 'F': {127, 9, 9, 9, 1},
	'G': {62, 65, 73, 73, 58}, 'H': {127, 8, 8, 8, 127},
	'I': {0, 65, 127, 65, 0}, 'J': {32, 65, 65, 63, 1},
	'K': {127, 8, 20, 34, 65}, 'L': {127, 64, 64, 64, 64},
	'M': {127, 2, 4, 2, 127}, 'N': {127, 4, 8, 16, 127},
	'O': {62, 65, 65, 65, 62}, 'P': {127, 9, 9, 9, 6},
	'Q': {62, 65, 81, 33, 94}, 'R': {127, 9, 25, 41, 70},
	'S': {38, 73, 73, 73, 50}, 'T': {1, 1, 127, 1, 1},
	'U': {63, 64, 64, 64, 63}, 'V': {31, 32, 64, 32, 31},
	'W': {127, 32, 16, 32, 127}, 'X': {99, 20, 8, 20, 99},
	'Y': {3, 4, 120, 4, 3}, 'Z': {97, 81, 73, 69, 67},
	'0': {62, 81, 73, 69, 62}, '1': {0, 66, 127, 64, 0},
	'2': {98, 81, 73, 73, 70}, '3': {34, 65, 73, 73, 54},
	'4': {15, 8, 8, 127, 8}, '5': {39, 69, 69, 69, 57},
	'6': {62, 73, 73, 73, 50}, '7': {1, 1, 113, 9, 7},
	'8': {54, 73, 73, 73, 54}, '9': {38, 73, 73, 73, 62},
	'#': {20, 127, 20, 127, 20}, '?': {2, 1, 89, 9, 6},
	'.': {0, 96, 96, 0, 0}, '-': {8, 8, 8, 8, 8},
	'_': {64, 64, 64, 64, 64}, '/': {32, 16, 8, 4, 2},
	':': {0, 54, 54, 0, 0}, ',': {0, 64, 48, 0, 0},
	';': {0, 64, 54, 0, 0}, '+': {8, 8, 62, 8, 8},
	'\'': {0, 0, 7, 0, 0}, '"': {0, 7, 0, 7, 0},
	'(': {0, 28, 34, 65, 0}, ')': {0, 65, 34, 28, 0},
	'[': {0, 127, 65, 65, 0}, ']': {0, 65, 65, 127, 0},
	'|': {0, 0, 127, 0, 0}, '\\': {2, 4, 8, 16, 32},
	'@': {62, 65, 93, 85, 94}, '=': {20, 20, 20, 20, 20},
	'!': {0, 0, 95, 0, 0}, '%': {35, 19, 8, 100, 98},
	'&': {54, 73, 85, 34, 80}, '*': {20, 8, 62, 8, 20},
	'$': {36, 42, 127, 42, 18}, '<': {8, 20, 34, 65, 0},
	'>': {0, 65, 34, 20, 8}, '^': {4, 2, 1, 2, 4},
	'`': {0, 1, 2, 4, 0}, '~': {8, 4, 8, 16, 8},
	'{': {8, 54, 65, 65, 0}, '}': {0, 65, 65, 54, 8},
}

func (c canvas) text(s string, y, scale int) {
	limit := (width - 32) / (6 * scale)
	if len(s) > limit {
		s = s[:limit-3] + "..."
	}
	c.textAt(s, (width-(len(s)*6-1)*scale)/2, y, scale)
}

func (c canvas) textAt(s string, x, y, scale int) {
	c.textLayer(s, x, y, float64(scale), 0, 0xf6fbff)
}

func (c canvas) textLayer(s string, x, y int, scale float64, outline int, ink uint32) {
	// Snap each 5×7 glyph to whole pixels. Fractional scales let small
	// labels shrink by a few pixels without halving their height.
	w, h := int(math.Round(5*scale)), int(math.Round(7*scale))
	advance := int(math.Round(6 * scale))
	for i := range len(s) {
		ch := s[i]
		if 'a' <= ch && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		cols, ok := glyph[ch]
		if !ok {
			cols = glyph['?']
		}
		for j, bits := range cols {
			left, right := (j*w+2)/5, ((j+1)*w+2)/5
			for k := range 7 {
				if bits&(1<<k) != 0 {
					top, bottom := (k*h+3)/7, ((k+1)*h+3)/7
					c.box(x+left-outline, y+top-outline, right-left+2*outline, bottom-top+2*outline, ink)
				}
			}
		}
		x += advance
	}
}

// Keep ordinary timestamps on one line. Try a balanced word break before
// reducing the font. Omit a time that cannot fit rather than truncate it.
func (c canvas) subtitle(text string, y, cell, margin int) {
	w, h := c.Rect.Dx(), c.Rect.Dy()
	for ; cell > 0; cell-- {
		lines := subtitleLines(text, ((w-2*margin)/cell+1)/6)
		if len(lines) == 0 || y+(10*len(lines)-3)*cell >= h {
			continue
		}
		for _, line := range lines {
			x := (w - (6*len(line)-1)*cell) / 2
			// A dark edge preserves contrast on bright footage.
			c.textLayer(line, x, y, float64(cell), max(1, cell/3), 0x101c2c)
			c.textAt(line, x, y, cell)
			y += 10 * cell
		}
		return
	}
}

func subtitleLines(text string, limit int) []string {
	if len(text) <= limit {
		return []string{text}
	}
	if len(text) > 2*limit+1 {
		return nil
	}
	var lines []string
	for i, ch := range text {
		if ch != ' ' {
			continue
		}
		a, b := text[:i], strings.TrimLeft(text[i+1:], " ")
		if n := max(len(a), len(b)); n <= limit {
			lines = []string{a, b}
			limit = n - 1
		}
	}
	return lines
}
