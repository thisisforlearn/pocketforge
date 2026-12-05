package markdown

import (
	"strings"
	"testing"
)

func mustNotContain(t *testing.T, out, substr string) {
	t.Helper()
	if strings.Contains(out, substr) {
		t.Errorf("output %q must not contain %q", out, substr)
	}
}

func mustContain(t *testing.T, out, substr string) {
	t.Helper()
	if !strings.Contains(out, substr) {
		t.Errorf("output %q must contain %q", out, substr)
	}
}

func TestXSSScriptEscaped(t *testing.T) {
	out := Render("<script>alert(1)</script>")
	mustNotContain(t, out, "<script>")
	mustNotContain(t, out, "</script>")
	mustContain(t, out, "&lt;script&gt;alert(1)&lt;/script&gt;")
}

func TestXSSRawHTMLInHeadingAndBold(t *testing.T) {
	out := Render("# <script>alert(1)</script>")
	mustNotContain(t, out, "<script>")
	mustContain(t, out, "<h1>&lt;script&gt;")

	out = Render("**<img src=x onerror=alert(1)>**")
	mustNotContain(t, out, "<img")
	// The "onerror=" words remain as inert escaped text; the tag is gone.
	mustContain(t, out, "<strong>&lt;img")
}

func TestJavaScriptLinkNeutralized(t *testing.T) {
	out := Render("[click](javascript:alert(1))")
	mustNotContain(t, out, "javascript:")
	mustNotContain(t, out, "<a ")
	mustContain(t, out, "click")

	out = Render("[click](JaVaScRiPt:alert(1))")
	mustNotContain(t, out, "<a ")
	mustContain(t, out, "click")

	out = Render("[click](data:text/html;base64,SGVsbG8=)")
	mustNotContain(t, out, "<a ")
	mustNotContain(t, out, "data:")
}

func TestHeading(t *testing.T) {
	if got, want := Render("# Hello"), "<h1>Hello</h1>"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Render("### Deep **bold**"), "<h3>Deep <strong>bold</strong></h3>"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// No space after # is not a heading.
	if got := Render("#NoHeading"); !strings.HasPrefix(got, "<p>") {
		t.Errorf("expected paragraph for #NoHeading, got %q", got)
	}
	// Seven hashes is not a heading.
	if got := Render("####### Too many"); !strings.HasPrefix(got, "<p>") {
		t.Errorf("expected paragraph for 7 hashes, got %q", got)
	}
}

func TestBoldItalicCodeLink(t *testing.T) {
	cases := map[string]string{
		"**bold**":                    "<p><strong>bold</strong></p>",
		"*italic*":                    "<p><em>italic</em></p>",
		"`code`":                      "<p><code>code</code></p>",
		"[text](https://example.com)": `<p><a href="https://example.com">text</a></p>`,
		"[text](/local/path)":         `<p><a href="/local/path">text</a></p>`,
		"[text](#anchor)":             `<p><a href="#anchor">text</a></p>`,
		"[text](mailto:a@b.com)":      `<p><a href="mailto:a@b.com">text</a></p>`,
	}
	for src, want := range cases {
		if got := Render(src); got != want {
			t.Errorf("Render(%q) = %q, want %q", src, got, want)
		}
	}
	// Combined inline constructs in one paragraph.
	out := Render("a **b** and *c* and `d` and [e](https://x.test)")
	mustContain(t, out, "<strong>b</strong>")
	mustContain(t, out, "<em>c</em>")
	mustContain(t, out, "<code>d</code>")
	mustContain(t, out, `<a href="https://x.test">e</a>`)
}

func TestInlineCodePreservedLiterally(t *testing.T) {
	out := Render("`**not bold**`")
	if want := "<p><code>**not bold**</code></p>"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestNestedEmphasisNoBugs(t *testing.T) {
	out := Render("**bold and *italic* end**")
	mustContain(t, out, "<strong>bold and <em>italic</em> end</strong>")

	out = Render("*italic and **bold** end*")
	mustContain(t, out, "<em>italic and <strong>bold</strong> end</em>")

	out = Render("***both***")
	mustContain(t, out, "<strong><em>both</em></strong>")
}

func TestNoEmphasisMatchingAcrossParagraphs(t *testing.T) {
	out := Render("**start\n\nend**")
	mustNotContain(t, out, "<strong>")
	// Each paragraph is its own <p>.
	if n := strings.Count(out, "<p>"); n != 2 {
		t.Errorf("expected 2 paragraphs, got %d in %q", n, out)
	}
}

func TestFencedCodePreservedLiterally(t *testing.T) {
	src := "```go\n**not bold**\n<script>alert(1)</script>\n# not a heading\n```"
	out := Render(src)
	mustNotContain(t, out, "<strong>")
	mustNotContain(t, out, "<script>")
	mustNotContain(t, out, "<h1>")
	mustContain(t, out, "<pre><code>**not bold**\n&lt;script&gt;alert(1)&lt;/script&gt;\n# not a heading</code></pre>")
}

func TestUnorderedListGrouping(t *testing.T) {
	out := Render("- one\n- two\n* three")
	mustContain(t, out, "<ul>")
	mustContain(t, out, "</ul>")
	if n := strings.Count(out, "<li>"); n != 3 {
		t.Errorf("expected 3 <li>, got %d in %q", n, out)
	}
	mustContain(t, out, "<li>one</li>")
	mustContain(t, out, "<li>two</li>")
	mustContain(t, out, "<li>three</li>")
	// Inline markup works inside items.
	out = Render("- **bold** item")
	mustContain(t, out, "<li><strong>bold</strong> item</li>")
}

func TestOrderedListGrouping(t *testing.T) {
	out := Render("1. one\n2. two\n10. ten")
	mustContain(t, out, "<ol>")
	mustContain(t, out, "</ol>")
	if n := strings.Count(out, "<li>"); n != 3 {
		t.Errorf("expected 3 <li>, got %d in %q", n, out)
	}
	mustContain(t, out, "<li>one</li>")
	mustContain(t, out, "<li>ten</li>")
}

func TestParagraphSplit(t *testing.T) {
	out := Render("first paragraph\n\nsecond paragraph")
	if want := "<p>first paragraph</p>\n<p>second paragraph</p>"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	// A single newline stays in one paragraph.
	out = Render("line one\nline two")
	if n := strings.Count(out, "<p>"); n != 1 {
		t.Errorf("expected 1 paragraph, got %d in %q", n, out)
	}
}

func TestImage(t *testing.T) {
	out := Render("![alt text](https://example.com/a.png)")
	mustContain(t, out, `<img src="https://example.com/a.png" alt="alt text" loading="lazy">`)

	out = Render("![alt](javascript:alert(1))")
	mustNotContain(t, out, "<img")
	mustNotContain(t, out, "javascript:")
	mustContain(t, out, "alt")
}

func TestBlockquoteAndHorizontalRule(t *testing.T) {
	out := Render("> quoted **text**")
	mustContain(t, out, "<blockquote>")
	mustContain(t, out, "<p>quoted <strong>text</strong></p>")
	mustContain(t, out, "</blockquote>")

	out = Render("above\n\n---\n\nbelow")
	mustContain(t, out, "<hr>")
	mustContain(t, out, "<p>above</p>")
	mustContain(t, out, "<p>below</p>")
}

func TestRenderBaseRelativeRewrite(t *testing.T) {
	out := RenderBase("[guide](docs/guide.md) ![img](assets/a.png) [q](?x=1) [abs](https://example.com)", "/o/r/blob/main", "/o/r/raw/main")
	mustContain(t, out, `href="/o/r/blob/main/docs/guide.md"`)
	mustContain(t, out, `src="/o/r/raw/main/assets/a.png"`)
	mustContain(t, out, `href="?x=1"`)
	mustContain(t, out, `href="https://example.com"`)
}

func TestEmptyInput(t *testing.T) {
	if got := Render(""); got != "" {
		t.Errorf("expected empty output, got %q", got)
	}
	if got := Render("\n\n"); got != "" {
		t.Errorf("expected empty output for blank input, got %q", got)
	}
}
