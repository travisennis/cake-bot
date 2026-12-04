package telegram

import (
	"strings"
	"testing"
	"unicode/utf16"
)

func TestMarkdownToHTML(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"escape", `hello <world> & "friends"`, `hello &lt;world&gt; &amp; &#34;friends&#34;`},
		{"bold", `a **bold** b`, `a <b>bold</b> b`},
		{"italic star", `a *italic* b`, `a <i>italic</i> b`},
		{"italic underscore", `a _italic_ b`, `a <i>italic</i> b`},
		{"intraword underscore", `project_name_here`, `project_name_here`},
		{"inline code", "run `cake --help` now", `run <code>cake --help</code> now`},
		{"link", `[site](https://example.com?a=1&b=2)`, `<a href="https://example.com?a=1&amp;b=2">site</a>`},
		{"unsafe link", `[x](javascript:alert(1))`, `[x](javascript:alert(1))`},
		{"heading", `## Title`, `<b>Title</b>`},
		{"fence", "```go\nfmt.Println(\"<x>\")\n```", `<pre><code class="language-go">fmt.Println(&#34;&lt;x&gt;&#34;)</code></pre>`},
		{"unclosed fence", "```\ncode", `<pre><code>code</code></pre>`},
		{"nested", "**bold `code`**", `<b>bold <code>code</code></b>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MarkdownToHTML(tc.in); got != tc.want {
				t.Fatalf("MarkdownToHTML(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSplitHTMLBalancesTagsAndCountsVisibleUnits(t *testing.T) {
	text := "<b>" + strings.Repeat("x", 5000) + "</b>"
	chunks := SplitHTML(text)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	for i, chunk := range chunks {
		if strings.Count(chunk, "<b>") != 1 || strings.Count(chunk, "</b>") != 1 {
			t.Fatalf("chunk %d has unbalanced tags: %q", i, chunk)
		}
		visible := StripHTML(chunk)
		if got := len(utf16.Encode([]rune(visible))); got > 4096 {
			t.Fatalf("chunk %d visible units = %d", i, got)
		}
	}
	if got, want := StripHTML(strings.Join(chunks, "")), StripHTML(text); got != want {
		t.Fatalf("visible text = %q, want %q", got, want)
	}
}

func TestSplitHTMLLongCodeBlock(t *testing.T) {
	text := `<pre><code class="language-go">` + strings.Repeat("x", 5000) + `</code></pre>`
	chunks := SplitHTML(text)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	for i, chunk := range chunks {
		if !strings.HasPrefix(chunk, `<pre><code class="language-go">`) || !strings.HasSuffix(chunk, `</code></pre>`) {
			t.Fatalf("chunk %d is unbalanced: %q", i, chunk)
		}
	}
	if got, want := StripHTML(strings.Join(chunks, "")), StripHTML(text); got != want {
		t.Fatalf("visible text differs: got %d bytes, want %d", len(got), len(want))
	}
}

func TestSplitHTMLCountsEntitiesAndSupplements(t *testing.T) {
	text := strings.Repeat("&amp;", 3000) + strings.Repeat("😀", 2500)
	chunks := SplitHTML(text)
	if len(chunks) == 0 {
		t.Fatal("no chunks")
	}
	for i, chunk := range chunks {
		visible := StripHTML(chunk)
		if got := len(utf16.Encode([]rune(visible))); got > 4096 {
			t.Fatalf("chunk %d visible units = %d", i, got)
		}
	}
	if got, want := StripHTML(strings.Join(chunks, "")), StripHTML(text); got != want {
		t.Fatalf("visible text differs: got %d bytes, want %d", len(got), len(want))
	}
}

func TestStripHTML(t *testing.T) {
	if got, want := StripHTML("<b>hello</b> &amp; <code>world</code>"), "hello & world"; got != want {
		t.Fatalf("StripHTML = %q, want %q", got, want)
	}
}
