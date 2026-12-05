package terminalcanvas

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/windshare/windshare/core/catalog"
)

// EscapeText makes arbitrary display text inert before styling and measurement.
// Visible ASCII escapes preserve diagnostic meaning without letting user values
// move the cursor, split records, change bidi ordering, or hide rejected
// zero-width format characters.
func EscapeText(text string) string {
	var escaped strings.Builder
	escaped.Grow(len(text))

	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		if r == utf8.RuneError && size == 1 {
			appendByteEscape(&escaped, text[0])
			text = text[1:]
			continue
		}

		switch r {
		case '\n':
			escaped.WriteString(`\n`)
		case '\r':
			escaped.WriteString(`\r`)
		case '\t':
			escaped.WriteString(`\t`)
		default:
			switch {
			case r < 0x20 || r == 0x7f:
				appendByteEscape(&escaped, byte(r))
			case catalog.IsRejectedControlOrFormat(r) || r == '\u2028' || r == '\u2029':
				appendUnicodeEscape(&escaped, r)
			default:
				escaped.WriteRune(r)
			}
		}
		text = text[size:]
	}

	return escaped.String()
}

func appendByteEscape(dst *strings.Builder, value byte) {
	const hexadecimal = "0123456789abcdef"
	dst.WriteString(`\x`)
	dst.WriteByte(hexadecimal[value>>4])
	dst.WriteByte(hexadecimal[value&0x0f])
}

func appendUnicodeEscape(dst *strings.Builder, value rune) {
	width := 4
	prefix := `\u`
	if value > 0xffff {
		width = 8
		prefix = `\U`
	}
	dst.WriteString(prefix)
	digits := strconv.FormatInt(int64(value), 16)
	for padding := width - len(digits); padding > 0; padding-- {
		dst.WriteByte('0')
	}
	dst.WriteString(digits)
}
