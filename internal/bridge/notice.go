package bridge

import "strings"

const (
	// failureNoticeRunes bounds the error detail shown in a Telegram failure
	// notice. Telegram's own limit is 4096 characters; 1500 leaves room for
	// the surrounding notice, hints, and control buttons. The limit includes
	// the truncation marker.
	failureNoticeRunes = 1500
	failureTruncated   = "\n… (truncated)"
)

// sanitizeFailureNotice prepares cake's error text, including stderr, for a
// Telegram failure notice or the retained-error detail in /status. It removes
// terminal ANSI CSI/OSC and data-string sequences, drops non-printing control
// characters, collapses runs of blank lines, and truncates oversized text with
// a visible marker. The service log keeps the raw bounded stderr; callers must
// not use this helper for logs or persisted state.
func sanitizeFailureNotice(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = stripTerminalSequences(text)
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case r == 0x1b, r == 0x7f:
			return -1
		case r < 0x20:
			return -1
		case r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, text)
	text = normalizeFailureLines(text)
	return truncateFailureNotice(text)
}

// stripTerminalSequences removes escape sequences rather than printing their
// payloads. It handles CSI (ESC [ ... final), OSC (ESC ] ... BEL or ST), DCS/PM/
// APC/SOS strings, and the one- or two-byte escape forms.
func stripTerminalSequences(text string) string {
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == 0x1b {
			i++
			if i >= len(runes) {
				break
			}
			switch runes[i] {
			case '[':
				i = skipCSISequence(runes, i+1)
			case ']':
				i = skipStringSequence(runes, i+1)
			case 'P', '^', '_', 'X':
				i = skipStringSequence(runes, i+1)
			default:
				// nF escape: optional intermediates, then one final rune.
				for i < len(runes) && runes[i] >= 0x20 && runes[i] <= 0x2f {
					i++
				}
				if i < len(runes) {
					i++
				}
			}
			continue
		}
		if r == 0x9b { // C1 CSI
			i = skipCSISequence(runes, i+1)
			continue
		}
		if r == 0x9d { // C1 OSC
			i = skipStringSequence(runes, i+1)
			continue
		}
		if r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f { // C1 DCS/SOS/PM/APC
			i = skipStringSequence(runes, i+1)
			continue
		}
		if r >= 0x80 && r <= 0x9f { // other C1 controls
			i++
			continue
		}
		out.WriteRune(r)
		i++
	}
	return out.String()
}

func skipCSISequence(runes []rune, i int) int {
	for i < len(runes) {
		r := runes[i]
		i++
		if r >= 0x40 && r <= 0x7e {
			return i
		}
	}
	return i
}

func skipStringSequence(runes []rune, i int) int {
	for i < len(runes) {
		switch {
		case runes[i] == 0x07 || runes[i] == 0x9c:
			return i + 1
		case runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\':
			return i + 2
		default:
			i++
		}
	}
	return i
}

func normalizeFailureLines(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			if blank || len(out) == 0 {
				continue
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func truncateFailureNotice(text string) string {
	runes := []rune(text)
	if len(runes) <= failureNoticeRunes {
		return text
	}
	keep := failureNoticeRunes - len([]rune(failureTruncated))
	if keep < 0 {
		keep = 0
	}
	body := strings.TrimRight(string(runes[:keep]), " \t\n")
	return body + failureTruncated
}
