package app

import "strings"

// Fitting text into the standby card's column. libass wraps only at the edge
// of the screen, so lines are measured and broken here, with the widths in
// textwidth_gen.go.

// kerningRoom is added to every measurement: the widths leave kerning out, and
// a line that is a hair too long would run off the card.
const kerningRoom = 1.03

// textWidth is how wide s is, in pixels of the 1920x1080 layout, at size.
func textWidth(face string, size float64, s string) float64 {
	widths := textWidths[face]
	total := 0
	for _, r := range s {
		w, ok := widths[r]
		if !ok {
			w = 620 // wider than most, so an unknown character errs on the safe side
		}
		total += int(w)
	}
	return float64(total) / 1000 * size * kerningRoom
}

// fitLines breaks s into at most maxLines lines no wider than width, ending
// the last with an ellipsis if it all does not fit.
func fitLines(face string, size, width float64, s string, maxLines int) []string {
	words := strings.Fields(s)
	if len(words) == 0 || maxLines < 1 {
		return nil
	}
	var lines []string
	cur := ""
	for i, w := range words {
		try := w
		if cur != "" {
			try = cur + " " + w
		}
		if textWidth(face, size, try) <= width || cur == "" {
			cur = try
			continue
		}
		lines = append(lines, cur)
		cur = w
		if len(lines) == maxLines {
			// Out of room: the rest goes on the last line, to be shortened.
			lines[maxLines-1] += " " + strings.Join(words[i:], " ")
			cur = ""
			break
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	last := len(lines) - 1
	if textWidth(face, size, lines[last]) > width || len(lines) > maxLines {
		lines = lines[:min(len(lines), maxLines)]
		last = len(lines) - 1
		lines[last] = shorten(face, size, width, lines[last])
	}
	return lines
}

// shorten trims s to fit width, with an ellipsis, at a word break if one is
// near the end.
func shorten(face string, size, width float64, s string) string {
	if textWidth(face, size, s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && textWidth(face, size, string(r)+"…") > width {
		r = r[:len(r)-1]
	}
	out := strings.TrimRight(string(r), " ,:;-–·")
	return out + "…"
}

// fitSize is the largest size from max down to min, in steps of two, at which
// s fits in width; min if none does.
func fitSize(face string, max, min int, width float64, s string) int {
	for size := max; size > min; size -= 2 {
		if textWidth(face, float64(size), s) <= width {
			return size
		}
	}
	return min
}
