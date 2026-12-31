package protonsdk

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzHTMLToText(f *testing.F) {
	for _, seed := range []string{
		"",
		"plain text",
		"<head><title>t</title></head><ul><li>one</li><li>two</li></ul><p>a</p><br><br><br><p>b</p><style>x{}</style>",
		"<html><head><meta charset=utf-8><title>t</title><style>p{}</style><body><p>Hello</p></body></html>",
		"<head/><p>Hello</p>",
		"<head><style>p{}</style>Hello there<br>bye",
		"<head><noscript><link href=x></noscript><template>t</template>x",
		"<svg><title/></svg><p>a</p>",
		"<HEAD><link rel=stylesheet href=x><div>quoted</div><p>reply</p>",
		"<p>a</p><head><head></head><p>b</p>",
		"<p>unclosed <b>bold <i>italic",
		"<script>alert(1)",
		"<style>p{color:red",
		"<script><!-- <script>",
		"<",
		"a < b",
		"<p",
		"<!--",
		"&", "&amp", "&#", "&#x;", "&#xZZ;", "&#99999999999;", "&nosuch;", "&lt;&gt;&amp;",
		"a\xff\xfeb",
		"<p>\xc3(</p>",
		"<p\xff>x</p>",
		"a\n\n\n\nb",
		"<p>a</p><p></p><p></p><p></p><p>b</p>",
		"x  \n\n\n y",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		got := htmlToText(body)
		if !utf8.ValidString(got) {
			t.Fatalf("htmlToText(%q) = %q, invalid UTF-8", body, got)
		}
		if strings.Contains(got, "\n\n\n") {
			t.Fatalf("htmlToText(%q) = %q, has 3+ consecutive newlines", body, got)
		}
	})
}
