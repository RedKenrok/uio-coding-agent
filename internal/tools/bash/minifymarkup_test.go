package bash

import (
	"strings"
	"testing"
)

// TestCompactMarkup protects the markup rewrite: XML loses the whitespace between its tags, HTML keeps one line break there so the page renders the same, and every place where whitespace is content keeps its bytes.
func TestCompactMarkup(t *testing.T) {
	for _, testCase := range []struct{ name, text, want string }{
		{
			name: "xml joins tags",
			text: "<?xml version=\"1.0\"?>\n<project>\n  <a>1</a>\n  <b>\n    <c>x  y</c>\n  </b>\n</project>\n",
			want: "<?xml version=\"1.0\"?><project><a>1</a><b><c>x  y</c></b></project>\n",
		},
		{
			name: "whitespace before the first tag keeps one line break",
			text: "\n  <a>\n</a>",
			want: "\n<a></a>",
		},
		{
			name: "whitespace without a line break stays",
			text: "<a> <b/> </a>",
			want: "<a> <b/> </a>",
		},
		{
			name: "text with indentation stays, as in a JUnit stack trace",
			text: "<testsuite>\n  <failure>\n    at run (test.js:1)\n    at main\n  </failure>\n</testsuite>",
			want: "<testsuite><failure>\n    at run (test.js:1)\n    at main\n  </failure></testsuite>",
		},
		{
			name: "xml:space preserve",
			text: "<a>\n  <b xml:space=\"preserve\">\n  <c/>\n  </b>\n</a>",
			want: "<a><b xml:space=\"preserve\">\n  <c/>\n  </b></a>",
		},
		{
			name: "comments and CDATA",
			text: "<a>\n  <!-- x\n   <b> -->\n  <![CDATA[ <b>\n ]]>\n</a>",
			want: "<a><!-- x\n   <b> --><![CDATA[ <b>\n ]]></a>",
		},
		{
			name: "doctype with an internal subset",
			text: "<!DOCTYPE a [\n  <!ENTITY b \"c\">\n]>\n<a>\n  <b/>\n</a>",
			want: "<!DOCTYPE a [\n  <!ENTITY b \"c\">\n]><a><b/></a>",
		},
		{
			name: "quoted > in an attribute",
			text: "<a title=\"x > y\">\n  <b/>\n</a>",
			want: "<a title=\"x > y\"><b/></a>",
		},
		{
			name: "html keeps line breaks and preserved elements",
			text: "<!DOCTYPE html>\n<html>\n  <body>\n    <p>a <b>b</b>\n    <i>c</i>\n    <br>\n    <pre>\n  x\n\n    </pre>\n    <textarea>\n  y\n    </textarea>\n    <script>\n  if (a < b) { x = \"</p>\" }\n    </SCRIPT>\n  </body>\n</html>\n",
			want: "<!DOCTYPE html><html>\n<body>\n<p>a <b>b</b>\n<i>c</i>\n<br>\n<pre>\n  x\n\n    </pre>\n<textarea>\n  y\n    </textarea>\n<script>\n  if (a < b) { x = \"</p>\" }\n    </SCRIPT>\n</body>\n</html>\n",
		},
		{
			name: "html ignores a stray end tag",
			text: "<html>\n  <div>\n  </div>\n  </div>\n</html>",
			want: "<html>\n<div>\n</div>\n</div>\n</html>",
		},
		{
			name: "html end tag closes unclosed elements",
			text: "<html>\n  <ul>\n    <li>a\n    <li>b\n  </ul>\n</html>",
			want: "<html>\n<ul>\n<li>a\n    <li>b\n  </ul>\n</html>",
		},
	} {
		if got := compactMarkup(testCase.text); got != testCase.want {
			t.Errorf("%s:\ngot  %q\nwant %q", testCase.name, got, testCase.want)
		}
	}
}

// TestCompactMarkupLeavesOtherOutput protects the rule that output which is not one whole document stays byte for byte, because the text around or after broken markup may be what the model needs.
func TestCompactMarkupLeavesOtherOutput(t *testing.T) {
	for _, unchanged := range []string{
		"plain text\n",
		"log line\n<a>\n  <b/>\n</a>\n",
		"<a>\n  <b/>\n</a>\ntrailing text\n",
		"<a>\n  <b/>\n</a>\n<c>\n</c>\n",
		"<a>\n  <b>\n",
		"<a>\n  </b>\n</a>",
		"</a>\n<a>\n</a>",
		"<a x=\"1>\n</a>",
		"<a>\n  <!-- open\n</a>",
		"<html>\n  <script>\n  x\n</html>",
		"<1a>\n</1a>",
		"a < b\n",
	} {
		if got := compactMarkup(unchanged); got != unchanged {
			t.Errorf("compactMarkup(%q) = %q", unchanged, got)
		}
	}
}

// TestMinifyCompactsMarkup protects the place of the markup transform in the lossless stage, with its name in the label.
func TestMinifyCompactsMarkup(t *testing.T) {
	text := "<urlset>\n" + strings.Repeat("  <url>\n    <loc>https://example.com/</loc>\n  </url>\n", 40) + "</urlset>\n"
	got, minification := Minify("curl -s https://example.com/sitemap.xml", text, within(4096))
	if minification == nil || len(minification.Transforms) != 1 || minification.Transforms[0].Name != "markup" || got != "<urlset>"+strings.Repeat("<url><loc>https://example.com/</loc></url>", 40)+"</urlset>\n" {
		t.Fatal(minification, got)
	}
	if got, minification := Minify("cat sitemap.xml", text, within(4096)); got != text || minification != nil {
		t.Fatal("a file viewer's output must stay unchanged", minification)
	}
}
