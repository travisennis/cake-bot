package telegram

import (
	"html"
	"strings"
	"unicode/utf8"
)

// EscapeHTML escapes text for Telegram's HTML parse mode.
func EscapeHTML(text string) string {
	return html.EscapeString(text)
}

// MarkdownToHTML renders the conservative Markdown subset cake uses. It
// supports fenced code, inline code, bold, italic, links, and headings. All
// other text is escaped; unsupported Markdown is left literal.
func MarkdownToHTML(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if lang, ok := fenceStart(lines[i]); ok {
			i++
			var code []string
			for i < len(lines) && !fenceEnd(lines[i]) {
				code = append(code, lines[i])
				i++
			}
			if i < len(lines) {
				i++
			}
			class := ""
			if lang != "" {
				class = ` class="language-` + html.EscapeString(lang) + `"`
			}
			out = append(out, "<pre><code"+class+">"+html.EscapeString(strings.Join(code, "\n"))+"</code></pre>")
			continue
		}
		out = append(out, renderMarkdownLine(lines[i]))
		i++
	}
	return strings.Join(out, "\n")
}

func fenceStart(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "```") {
		return "", false
	}
	lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
	if i := strings.IndexAny(lang, " \t"); i >= 0 {
		lang = lang[:i]
	}
	if !validLanguage(lang) {
		lang = ""
	}
	return lang, true
}

func fenceEnd(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	return strings.HasPrefix(trimmed, "```") && strings.TrimSpace(strings.TrimPrefix(trimmed, "```")) == ""
}

func validLanguage(lang string) bool {
	if lang == "" {
		return true
	}
	for _, r := range lang {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '+' {
			continue
		}
		return false
	}
	return true
}

func renderMarkdownLine(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmed, "#") {
		n := 0
		for n < len(trimmed) && trimmed[n] == '#' {
			n++
		}
		if n >= 1 && n <= 6 && len(trimmed) > n && (trimmed[n] == ' ' || trimmed[n] == '\t') {
			return "<b>" + renderInline(strings.TrimSpace(trimmed[n:]), 0) + "</b>"
		}
	}
	return renderInline(line, 0)
}

func renderInline(text string, depth int) string {
	if depth > 4 {
		return html.EscapeString(text)
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '`' {
			if j := strings.IndexByte(text[i+1:], '`'); j >= 0 {
				content := text[i+1 : i+1+j]
				out.WriteString("<code>" + html.EscapeString(content) + "</code>")
				i += j + 2
				continue
			}
		}
		if strings.HasPrefix(text[i:], "**") {
			if j := strings.Index(text[i+2:], "**"); j >= 0 {
				content := text[i+2 : i+2+j]
				if content != "" {
					out.WriteString("<b>" + renderInline(content, depth+1) + "</b>")
					i += j + 4
					continue
				}
			}
		}
		if text[i] == '[' {
			if labelEnd := strings.Index(text[i+1:], "]("); labelEnd >= 0 {
				labelEnd += i + 1
				if urlEnd := strings.IndexByte(text[labelEnd+2:], ')'); urlEnd >= 0 {
					urlEnd += labelEnd + 2
					label := text[i+1 : labelEnd]
					url := text[labelEnd+2 : urlEnd]
					if safeURL(url) {
						out.WriteString(`<a href="` + html.EscapeString(url) + `">` + renderInline(label, depth+1) + `</a>`)
						i = urlEnd + 1
						continue
					}
				}
			}
		}
		if text[i] == '*' {
			if j := strings.IndexByte(text[i+1:], '*'); j >= 0 {
				content := text[i+1 : i+1+j]
				if content != "" && !strings.HasPrefix(content, "*") {
					out.WriteString("<i>" + renderInline(content, depth+1) + "</i>")
					i += j + 2
					continue
				}
			}
		}
		if text[i] == '_' && (i == 0 || !isWordByte(text[i-1])) {
			if j := strings.IndexByte(text[i+1:], '_'); j >= 0 {
				content := text[i+1 : i+1+j]
				end := i + 1 + j
				if content != "" && (end+1 == len(text) || !isWordByte(text[end+1])) {
					out.WriteString("<i>" + renderInline(content, depth+1) + "</i>")
					i = end + 1
					continue
				}
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		out.WriteString(html.EscapeString(string(r)))
		i += size
	}
	return out.String()
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func safeURL(url string) bool {
	lower := strings.ToLower(strings.TrimSpace(url))
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "tg://") ||
		strings.HasPrefix(lower, "mailto:")
}

// SplitHTML divides rendered Telegram HTML at the 4096 UTF-16 unit limit,
// counting visible text rather than tag bytes. Open formatting tags are closed
// at a chunk boundary and reopened in the next chunk.
func SplitHTML(text string) []string {
	if text == "" {
		return nil
	}
	const limit = 4096
	var chunks []string
	var current strings.Builder
	var stack []string
	units := 0
	visible := false
	flush := func() {
		if !visible {
			return
		}
		for i := len(stack) - 1; i >= 0; i-- {
			current.WriteString("</" + htmlTagName(stack[i]) + ">")
		}
		chunks = append(chunks, current.String())
		current.Reset()
		for _, tag := range stack {
			current.WriteString(tag)
		}
		units = 0
		visible = false
	}
	for i := 0; i < len(text); {
		if text[i] == '<' {
			if j := strings.IndexByte(text[i:], '>'); j >= 0 {
				tag := text[i : i+j+1]
				if validHTMLTag(tag) {
					name := htmlTagName(tag)
					if strings.HasPrefix(tag, "</") {
						for k := len(stack) - 1; k >= 0; k-- {
							if htmlTagName(stack[k]) == name {
								stack = append(stack[:k], stack[k+1:]...)
								break
							}
						}
					} else if !strings.HasSuffix(tag, "/>") && !voidHTMLTag(name) {
						stack = append(stack, tag)
					}
					current.WriteString(tag)
					i += j + 1
					continue
				}
			}
		}
		if text[i] == '&' {
			if j := strings.IndexByte(text[i:], ';'); j > 0 {
				entity := text[i : i+j+1]
				n := entityUnits(entity)
				if units+n > limit {
					flush()
				}
				current.WriteString(entity)
				units += n
				visible = true
				i += j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		n := 1
		if r > 0xffff {
			n = 2
		}
		if units+n > limit {
			flush()
		}
		current.WriteRune(r)
		units += n
		visible = true
		i += size
	}
	if visible {
		for i := len(stack) - 1; i >= 0; i-- {
			current.WriteString("</" + htmlTagName(stack[i]) + ">")
		}
		chunks = append(chunks, current.String())
	}
	return chunks
}

func validHTMLTag(tag string) bool {
	if len(tag) < 3 || tag[0] != '<' || tag[len(tag)-1] != '>' {
		return false
	}
	i := 1
	if tag[i] == '/' {
		i++
	}
	return i < len(tag)-1 && ((tag[i] >= 'a' && tag[i] <= 'z') || (tag[i] >= 'A' && tag[i] <= 'Z'))
}

func htmlTagName(tag string) string {
	trimmed := strings.TrimPrefix(tag, "</")
	trimmed = strings.TrimPrefix(trimmed, "<")
	trimmed = strings.TrimSuffix(trimmed, "/>")
	trimmed = strings.TrimSuffix(trimmed, ">")
	if i := strings.IndexAny(trimmed, " \t\r\n"); i >= 0 {
		trimmed = trimmed[:i]
	}
	return strings.ToLower(trimmed)
}

func voidHTMLTag(name string) bool {
	switch name {
	case "br", "hr", "img", "meta", "link", "input":
		return true
	default:
		return false
	}
}

func entityUnits(entity string) int {
	decoded := html.UnescapeString(entity)
	n := 0
	for _, r := range decoded {
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
	}
	if n == 0 {
		return 1
	}
	return n
}

// StripHTML returns the visible text of a rendered HTML message. It is used
// only for the plain-text retry after Telegram rejects an HTML message.
func StripHTML(text string) string {
	var out strings.Builder
	inTag := false
	for _, r := range text {
		switch {
		case r == '<':
			inTag = true
		case r == '>' && inTag:
			inTag = false
		case !inTag:
			out.WriteRune(r)
		}
	}
	return html.UnescapeString(out.String())
}
