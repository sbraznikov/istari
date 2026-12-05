package tui

import (
	"fmt"
	"math"
	"strconv"
)

// minContrast is the lowest contrast of text on the background that
// istari theme check accepts (spec section 10.5, WCAG AA).
const minContrast = 4.5

// CheckTheme returns the warnings of istari theme check for th: the text
// roles whose contrast on bg is below 4.5:1, and the pairs it cannot check
// because a color is a terminal color number. It does not check a pair
// with a default color (spec section 10.5).
func CheckTheme(th Theme) []string {
	var warnings []string
	for _, fg := range []Role{RoleText, RoleTextDim} {
		if th.Colors[fg] == ColorDefault || th.Colors[RoleBg] == ColorDefault {
			// The terminal sets a default color, so there is nothing to check.
			continue
		}
		f, fok := th.Colors[fg].rgb()
		b, bok := th.Colors[RoleBg].rgb()
		if !fok || !bok {
			warnings = append(warnings, fmt.Sprintf("%s on %s: contrast not checked: a terminal color number has no fixed RGB value", fg, RoleBg))
			continue
		}
		if ratio := contrast(f, b); ratio < minContrast {
			shown := math.Round(ratio*100) / 100
			if shown >= minContrast {
				// Round down, so that 4.499 does not show as 4.50.
				shown = math.Floor(ratio*100) / 100
			}
			warnings = append(warnings, fmt.Sprintf("%s on %s: contrast %.2f:1 is below %.1f:1", fg, RoleBg, shown, minContrast))
		}
	}
	return warnings
}

// rgb returns the red, green and blue of a "#rrggbb" color; ok is false
// for a terminal color number.
func (c Color) rgb() (rgb [3]uint8, ok bool) {
	if !hexRe.MatchString(string(c)) {
		return rgb, false
	}
	for i := range 3 {
		v, err := strconv.ParseUint(string(c[1+2*i:3+2*i]), 16, 8)
		if err != nil {
			return rgb, false
		}
		rgb[i] = uint8(v)
	}
	return rgb, true
}

// contrast is the WCAG 2 contrast ratio of two colors.
func contrast(a, b [3]uint8) float64 {
	la, lb := luminance(a), luminance(b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}

// luminance is the WCAG 2 relative luminance of a color.
func luminance(c [3]uint8) float64 {
	var lin [3]float64
	for i, v := range c {
		s := float64(v) / 255
		if s <= 0.04045 {
			lin[i] = s / 12.92
		} else {
			lin[i] = math.Pow((s+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*lin[0] + 0.7152*lin[1] + 0.0722*lin[2]
}
