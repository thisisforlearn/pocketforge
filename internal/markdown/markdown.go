// Package markdown renders a safe subset of Markdown to HTML.
//
// All raw HTML in the source is escaped first; the Markdown constructs
// below (headings, paragraphs, lists, quotes, code, emphasis, links and
// images) are then recognised on the already-escaped text. No external
// dependencies are used.
package markdown

import (
	"html"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var attrURLRe = regexp.MustCompile(`(href|src)="([^"]*)"`)

// RenderBase renders like Render but rewrites schemeless relative link/image
// URLs against the given bases (e.g. a README at /owner/repo/blob/main).
// hrefs use linkBase, img srcs use imgBase; empty base leaves URLs relative.
func RenderBase(src, linkBase, imgBase string) string {
	out := Render(src)
	if linkBase == "" && imgBase == "" {
		return out
	}
	return attrURLRe.ReplaceAllStringFunc(out, func(m string) string {
		parts := attrURLRe.FindStringSubmatch(m)
		attr, u := parts[1], parts[2]
		base := linkBase
		if attr == "src" {
			base = imgBase
		}
		if base == "" || !isRelativeURL(u) {
			return m
		}
		// split ?query / #fragment suffix
		suffix := ""
		p := u
		if i := strings.IndexAny(u, "?#"); i >= 0 {
			p, suffix = u[:i], u[i:]
		}
		joined := strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(path.Clean("/"+p), "/")
		return attr + `="` + joined + suffix + `"`
	})
}

func isRelativeURL(u string) bool {
	if u == "" || strings.HasPrefix(u, "/") || strings.HasPrefix(u, "#") || strings.HasPrefix(u, "?") {
		return false
	}
	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
		return false
	}
	return isAllowedURL(u, true)
}

// Render converts src (a safe Markdown subset) to a safe HTML string.
func Render(src string) string {
	if src == "" {
		return ""
	}
	escaped := html.EscapeString(src)
	escaped = strings.ReplaceAll(escaped, "\r\n", "\n")
	escaped = strings.ReplaceAll(escaped, "\r", "\n")
	lines := strings.Split(escaped, "\n")
	blocks := parseBlocks(lines)
	return strings.Join(blocks, "\n")
}

// parseBlocks renders already-escaped lines into HTML blocks.
func parseBlocks(lines []string) []string {
	var out []string
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block: content is taken literally (already escaped).
		if strings.HasPrefix(trimmed, "```") {
			i++
			var content []string
			for i < len(lines) {
				if strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
					i++
					break
				}
				content = append(content, lines[i])
				i++
			}
			out = append(out, "<pre><code>"+strings.Join(content, "\n")+"</code></pre>")
			continue
		}

		// Horizontal rule.
		if isHorizontalRule(line) {
			out = append(out, "<hr>")
			i++
			continue
		}

		// ATX heading.
		if level, content, ok := parseHeading(line); ok {
			n := strconv.Itoa(level)
			out = append(out, "<h"+n+">"+inlineHTML(content)+"</h"+n+">")
			i++
			continue
		}

		// Blockquote: consecutive '>' lines, parsed recursively.
		if isBlockquote(line) {
			var inner []string
			for i < len(lines) && isBlockquote(lines[i]) {
				inner = append(inner, stripBlockquote(lines[i]))
				i++
			}
			innerBlocks := parseBlocks(inner)
			if len(innerBlocks) == 0 {
				out = append(out, "<blockquote></blockquote>")
			} else {
				out = append(out, "<blockquote>\n"+strings.Join(innerBlocks, "\n")+"\n</blockquote>")
			}
			continue
		}

		// Unordered list.
		if _, ok := unorderedContent(line); ok {
			var items []string
			for i < len(lines) {
				content, ok := unorderedContent(lines[i])
				if !ok {
					break
				}
				items = append(items, "<li>"+inlineHTML(strings.TrimSpace(content))+"</li>")
				i++
			}
			out = append(out, "<ul>\n"+strings.Join(items, "\n")+"\n</ul>")
			continue
		}

		// Ordered list.
		if _, ok := orderedContent(line); ok {
			var items []string
			for i < len(lines) {
				content, ok := orderedContent(lines[i])
				if !ok {
					break
				}
				items = append(items, "<li>"+inlineHTML(strings.TrimSpace(content))+"</li>")
				i++
			}
			out = append(out, "<ol>\n"+strings.Join(items, "\n")+"\n</ol>")
			continue
		}

		// Paragraph: consecutive lines until a blank line or another block.
		start := i
		i++
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" && !isBlockStart(lines[i]) {
			i++
		}
		para := strings.Join(lines[start:i], "\n")
		out = append(out, "<p>"+inlineHTML(strings.TrimSpace(para))+"</p>")
	}
	return out
}

func isBlockStart(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "```") {
		return true
	}
	if isHorizontalRule(line) {
		return true
	}
	if _, _, ok := parseHeading(line); ok {
		return true
	}
	if isBlockquote(line) {
		return true
	}
	if _, ok := unorderedContent(line); ok {
		return true
	}
	if _, ok := orderedContent(line); ok {
		return true
	}
	return false
}

func isHorizontalRule(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 {
		return false
	}
	// Remove internal spaces/tabs so "- - -" style also counts.
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, t)
	if len(compact) < 3 {
		return false
	}
	c := compact[0]
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	for i := 1; i < len(compact); i++ {
		if compact[i] != c {
			return false
		}
	}
	return true
}

// parseHeading parses "# ..." through "###### ..." (a space is required).
func parseHeading(line string) (level int, content string, ok bool) {
	s := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(s) && s[n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return 0, "", false
	}
	if n >= len(s) || (s[n] != ' ' && s[n] != '\t') {
		return 0, "", false
	}
	content = strings.TrimSpace(s[n+1:])
	// Strip an optional closing run of hashes preceded by a space ("# Hi #").
	if strings.HasSuffix(content, "#") {
		stripped := strings.TrimRight(content, "#")
		if len(stripped) < len(content) && strings.HasSuffix(stripped, " ") {
			content = strings.TrimSpace(stripped)
		}
	}
	return n, content, true
}

// Note: source is escaped before parsing, so a blockquote marker has
// already become "&gt;". Accept a raw ">" too for robustness.

func isBlockquote(line string) bool {
	s := strings.TrimLeft(line, " \t")
	return strings.HasPrefix(s, ">") || strings.HasPrefix(s, "&gt;")
}

func stripBlockquote(line string) string {
	s := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(s, "&gt;") {
		s = s[len("&gt;"):]
	} else {
		s = strings.TrimPrefix(s, ">")
	}
	if strings.HasPrefix(s, " ") || strings.HasPrefix(s, "\t") {
		s = s[1:]
	}
	return s
}

func unorderedContent(line string) (string, bool) {
	s := strings.TrimLeft(line, " \t")
	if len(s) >= 2 && (s[0] == '-' || s[0] == '*') && (s[1] == ' ' || s[1] == '\t') {
		return s[2:], true
	}
	return "", false
}

func orderedContent(line string) (string, bool) {
	s := strings.TrimLeft(line, " \t")
	j := 0
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j == 0 || j >= len(s) || s[j] != '.' {
		return "", false
	}
	if j+1 >= len(s) || (s[j+1] != ' ' && s[j+1] != '\t') {
		return "", false
	}
	return s[j+2:], true
}

// --- Inline processing ---------------------------------------------------

func inlineHTML(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		c := s[i]

		// Inline code: contents are literal.
		if c == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end != -1 {
				content := s[i+1 : i+1+end]
				if content != "" {
					b.WriteString("<code>")
					b.WriteString(content)
					b.WriteString("</code>")
					i += 1 + end + 1
					continue
				}
			}
			b.WriteByte(c)
			i++
			continue
		}

		// Image: ![alt](url)
		if c == '!' && i+1 < len(s) && s[i+1] == '[' {
			if alt, url, consumed, ok := parseLinkAt(s, i+1); ok {
				if isAllowedImageURL(url) {
					b.WriteString(`<img src="`)
					b.WriteString(url)
					b.WriteString(`" alt="`)
					b.WriteString(alt)
					b.WriteString(`" loading="lazy">`)
				} else {
					// Disallowed: plain text (the alt), no tag.
					b.WriteString(alt)
				}
				i += 1 + consumed
				continue
			}
			b.WriteByte(c)
			i++
			continue
		}

		// Link: [text](url)
		if c == '[' {
			if text, url, consumed, ok := parseLinkAt(s, i); ok {
				if isAllowedLinkURL(url) {
					b.WriteString(`<a href="`)
					b.WriteString(url)
					b.WriteString(`">`)
					b.WriteString(inlineHTML(text))
					b.WriteString("</a>")
				} else {
					// Disallowed (e.g. javascript:): plain text, no href.
					b.WriteString(inlineHTML(text))
				}
				i += consumed
				continue
			}
			b.WriteByte(c)
			i++
			continue
		}

		// Triple emphasis: ***text***
		if c == '*' && strings.HasPrefix(s[i:], "***") {
			if end := findClosingTriple(s, i+3); end != -1 {
				content := s[i+3 : end]
				if content != "" {
					b.WriteString("<strong><em>")
					b.WriteString(inlineHTML(content))
					b.WriteString("</em></strong>")
					i = end + 3
					continue
				}
			}
			// Fall through to bold handling below.
		}

		// Bold: **text**
		if c == '*' && i+1 < len(s) && s[i+1] == '*' {
			if end := findClosingBold(s, i+2); end != -1 {
				content := s[i+2 : end]
				if content != "" {
					b.WriteString("<strong>")
					b.WriteString(inlineHTML(content))
					b.WriteString("</strong>")
					i = end + 2
					continue
				}
			}
			b.WriteByte(c)
			i++
			continue
		}

		// Italic: *text*
		if c == '*' {
			if end := findClosingItalic(s, i+1); end != -1 {
				content := s[i+1 : end]
				if content != "" {
					b.WriteString("<em>")
					b.WriteString(inlineHTML(content))
					b.WriteString("</em>")
					i = end + 1
					continue
				}
			}
			b.WriteByte(c)
			i++
			continue
		}

		b.WriteByte(c)
		i++
	}
	return b.String()
}

// parseLinkAt parses "[text](url)" starting at s[start] == '['.
// It returns the text, the (first-token) URL, how many bytes from start it
// consumed, and whether parsing succeeded. Parentheses in the URL are
// balanced so e.g. "javascript:alert(1)" is consumed whole.
func parseLinkAt(s string, start int) (text, url string, consumed int, ok bool) {
	if start >= len(s) || s[start] != '[' {
		return "", "", 0, false
	}
	closeRel := strings.IndexByte(s[start+1:], ']')
	if closeRel == -1 {
		return "", "", 0, false
	}
	cb := start + 1 + closeRel
	text = s[start+1 : cb]
	if cb+1 >= len(s) || s[cb+1] != '(' {
		return "", "", 0, false
	}
	depth := 0
	end := -1
	for j := cb + 1; j < len(s); j++ {
		switch s[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = j
			}
		}
		if end != -1 {
			break
		}
	}
	if end == -1 {
		return "", "", 0, false
	}
	raw := strings.TrimSpace(s[cb+2 : end])
	if fields := strings.Fields(raw); len(fields) > 0 {
		url = fields[0]
	} else {
		url = ""
	}
	return text, url, end - start + 1, true
}

func isAllowedLinkURL(u string) bool {
	return isAllowedURL(u, true)
}

func isAllowedImageURL(u string) bool {
	return isAllowedURL(u, false)
}

// isAllowedURL permits http(s)/mailto (links only), root-relative, fragment,
// and schemeless relative URLs (docs/guide.md, ./x.png — the dominant README
// style). It rejects protocol-relative //host, backslash tricks, control
// chars, and any other scheme (javascript:, data:, vbscript: …).
func isAllowedURL(u string, isLink bool) bool {
	if u == "" || strings.Contains(u, "\\") {
		return false
	}
	for _, r := range u {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	if strings.HasPrefix(u, "//") {
		return false
	}
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, "#") {
		return true
	}
	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return true
	}
	if isLink && strings.HasPrefix(lower, "mailto:") {
		return true
	}
	// schemeless relative: no ':' before the first '/', '?' or '#'
	for i, r := range u {
		if r == ':' {
			return false
		}
		if r == '/' || r == '?' || r == '#' {
			_ = i
			break
		}
	}
	return true
}

// skipCodeSpan returns the index just after the closing backtick of a code
// span starting at s[i] == '`', or -1 if there is none.
func skipCodeSpan(s string, i int) int {
	end := strings.IndexByte(s[i+1:], '`')
	if end == -1 {
		return -1
	}
	return i + 1 + end + 1
}

// skipLinkLike returns the index just after a link/image starting at i.
func skipLinkLike(s string, i int) int {
	start := i
	if s[i] == '!' {
		start = i + 1
	}
	if start >= len(s) || s[start] != '[' {
		return -1
	}
	_, _, consumed, ok := parseLinkAt(s, start)
	if !ok {
		return -1
	}
	return start + consumed
}

func findClosingTriple(s string, start int) int {
	for i := start; i < len(s); {
		switch {
		case s[i] == '`':
			if n := skipCodeSpan(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '['):
			if n := skipLinkLike(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case strings.HasPrefix(s[i:], "***"):
			return i
		default:
			i++
		}
	}
	return -1
}

func findClosingBold(s string, start int) int {
	for i := start; i < len(s); {
		switch {
		case s[i] == '`':
			if n := skipCodeSpan(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '['):
			if n := skipLinkLike(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case strings.HasPrefix(s[i:], "***"):
			if end := findClosingTriple(s, i+3); end != -1 {
				i = end + 3
				continue
			}
			i++
		case strings.HasPrefix(s[i:], "**"):
			return i
		default:
			i++
		}
	}
	return -1
}

func findClosingItalic(s string, start int) int {
	for i := start; i < len(s); {
		switch {
		case s[i] == '`':
			if n := skipCodeSpan(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '['):
			if n := skipLinkLike(s, i); n != -1 {
				i = n
				continue
			}
			i++
		case strings.HasPrefix(s[i:], "***"):
			if end := findClosingTriple(s, i+3); end != -1 {
				i = end + 3
				continue
			}
			i++
		case strings.HasPrefix(s[i:], "**"):
			// Skip a whole bold span so its markers cannot close the italic.
			if end := findClosingBold(s, i+2); end != -1 {
				i = end + 2
				continue
			}
			i += 2
		case s[i] == '*':
			return i
		default:
			i++
		}
	}
	return -1
}
