package jsstring

import (
	"strings"
	"unicode"
)

func TrimSpace(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == '\u2028' || r == '\u2029' ||
			r == '\ufeff' || unicode.Is(unicode.Zs, r)
	})
}
