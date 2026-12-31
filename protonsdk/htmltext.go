package protonsdk

import (
	"strings"

	"golang.org/x/net/html"
)

// blockTags end a line in the plain-text rendering.
var blockTags = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "table": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"blockquote": true, "pre": true, "hr": true, "ul": true, "ol": true,
}

// headTags are the elements HTML allows inside head. Any other start tag
// ends the head, as does text outside the hidden elements, as in a browser:
// the end tag of head may be left out, and a head that hid everything after
// it would empty the mail.
var headTags = map[string]bool{
	"base": true, "basefont": true, "bgsound": true, "link": true, "meta": true,
	"noframes": true, "noscript": true, "script": true, "style": true,
	"template": true, "title": true,
}

// hiddenTags are the elements whose content is never part of the message,
// inside the head or outside it.
var hiddenTags = map[string]bool{
	"noframes": true, "script": true, "style": true, "template": true,
	"title": true,
}

// htmlToText renders an HTML body as plain text for recipients whose
// preferences ask for text/plain (PGP/Inline, or a contact set to plain).
// Text content and line structure survive; markup, scripts and styles do
// not.
func htmlToText(body string) string {
	// The tokenizer passes invalid bytes through; the plain-text part must be
	// valid UTF-8, so replace them up front.
	body = strings.ToValidUTF8(body, "\uFFFD")
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	var out strings.Builder
	skip := 0
	inHead := false
	// noscript is hidden in the head only: in the body it is the fallback a
	// reader without scripts is meant to see.
	headNoscript := false
	lineBreak := func() {
		text := out.String()
		if text != "" && !strings.HasSuffix(text, "\n") {
			out.WriteString("\n")
		}
	}
	for {
		switch token := tokenizer.Next(); token {
		case html.ErrorToken:
			return strings.TrimSpace(collapseBlankLines(out.String())) + "\n"
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if tag == "head" {
				inHead = true
			} else if !headTags[tag] {
				inHead = false
			}
			selfClosed := token == html.SelfClosingTagToken && tag != "script" && tag != "style"
			if selfClosed {
				// The tokenizer would otherwise read the rest of the mail
				// as the content of a <title/>, and hide or garble it.
				tokenizer.NextIsNotRawText()
			} else if hiddenTags[tag] {
				skip++
			} else if tag == "noscript" && inHead {
				headNoscript = true
			}
			if tag == "br" {
				out.WriteString("\n")
			} else if blockTags[tag] {
				lineBreak()
			}
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if tag == "head" {
				inHead = false
			}
			if hiddenTags[tag] && skip > 0 {
				skip--
			}
			if tag == "noscript" {
				headNoscript = false
			}
			if blockTags[tag] {
				lineBreak()
			}
		case html.TextToken:
			if skip > 0 || headNoscript {
				continue
			}
			text := string(tokenizer.Text())
			words := strings.Fields(text)
			if inHead {
				if len(words) == 0 {
					continue
				}
				// As in a browser, text ends a head left unclosed.
				inHead = false
			}
			if len(words) == 0 {
				if text != "" {
					out.WriteString(" ")
				}
				continue
			}
			if strings.TrimLeft(text, " \t\r\n") != text {
				out.WriteString(" ")
			}
			out.WriteString(strings.Join(words, " "))
			if strings.TrimRight(text, " \t\r\n") != text {
				out.WriteString(" ")
			}
		}
	}
}

func collapseBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	blank := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
