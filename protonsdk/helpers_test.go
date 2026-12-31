package protonsdk

import (
	"net/mail"
	"slices"
	"strings"
	"testing"

	proton "github.com/ProtonMail/go-proton-api"
)

func TestFolderNameTrimsAndBoundsByRunes(t *testing.T) {
	tests := map[string]struct {
		in   string
		want string
		ok   bool
	}{
		"trimmed":             {"  Work  ", "Work", true},
		"empty":               {"", "", false},
		"blank":               {" \t ", "", false},
		"control inside":      {"a\tb", "", false},
		"newline inside":      {"a\nb", "", false},
		"at the limit":        {strings.Repeat("a", maxFolderName), strings.Repeat("a", maxFolderName), true},
		"over the limit":      {strings.Repeat("a", maxFolderName+1), "", false},
		"limit counts runes":  {strings.Repeat("é", maxFolderName), strings.Repeat("é", maxFolderName), true},
		"over limit in runes": {strings.Repeat("é", maxFolderName+1), "", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := folderName(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("folderName(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestIsSystemLabelAcceptsOnlyDigitIDs(t *testing.T) {
	for _, id := range []string{"0", "1", "15", "0042"} {
		if !isSystemLabel(id) {
			t.Errorf("isSystemLabel(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "a", "1a", "-1", "1 ", "abc123==", "١"} {
		if isSystemLabel(id) {
			t.Errorf("isSystemLabel(%q) = true, want false", id)
		}
	}
}

func TestMailAddressConversionSkipsNilAndKeepsOrder(t *testing.T) {
	rows := toMail([]*mail.Address{
		{Name: "Alice", Address: "alice@example.org"},
		nil,
		{Address: "bob@example.org"},
	})
	if len(rows) != 2 || rows[0].Name != "Alice" || rows[0].Address != "alice@example.org" ||
		rows[1].Name != "" || rows[1].Address != "bob@example.org" {
		t.Fatalf("toMail = %+v", rows)
	}
	if rows := toMail(nil); rows == nil || len(rows) != 0 {
		t.Fatalf("toMail(nil) = %#v, want an empty, non-nil list so it encodes as []", rows)
	}

	back := fromMail([]mailAddress{{Name: "Alice", Address: "alice@example.org"}, {Address: "bob@example.org"}})
	if len(back) != 2 || back[0].Name != "Alice" || back[0].Address != "alice@example.org" ||
		back[1].Name != "" || back[1].Address != "bob@example.org" {
		t.Fatalf("fromMail = %+v", back)
	}
	if got := fromMail(nil); len(got) != 0 {
		t.Fatalf("fromMail(nil) = %+v, want empty", got)
	}
}

func TestCollapseBlankLinesKeepsOneBlankAndTrimsLines(t *testing.T) {
	tests := map[string]struct{ in, want string }{
		"runs collapse":     {"a\n\n\n\nb", "a\n\nb"},
		"whitespace blanks": {"a\n  \n\t\nb", "a\n\nb"},
		"lines are trimmed": {"  x  \n\ty", "x\ny"},
		"single blank kept": {"a\n\nb", "a\n\nb"},
		"no blanks":         {"a\nb", "a\nb"},
		"leading blanks":    {"\n\na", "\na"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := collapseBlankLines(tc.in); got != tc.want {
				t.Fatalf("collapseBlankLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHTMLToTextKeepsListsAndSkipsHiddenContent(t *testing.T) {
	got := htmlToText("<head><title>t</title></head><ul><li>one</li><li>two</li></ul><p>a</p><br><br><br><p>b</p><style>x{}</style>")
	want := "one\ntwo\na\n\nb\n"
	if got != want {
		t.Fatalf("htmlToText = %q, want %q", got, want)
	}
}

// HTML lets the end tag of head be left out. The text after such a head is
// the message, and must not be hidden with it.
func TestHTMLToTextKeepsTheBodyAfterAnUnclosedHead(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"end tag left out", "<html><head><meta charset=utf-8><title>t</title><style>p{}</style><body><p>Hello</p></body></html>", "Hello\n"},
		{"self-closing", "<head/><p>Hello</p>", "Hello\n"},
		{"upper case, no body tag", "<HEAD><link rel=stylesheet href=x><div>quoted</div><p>reply</p>", "quoted\nreply\n"},
		{"opened twice, closed once", "<p>a</p><head><head></head><p>b</p>", "a\nb\n"},
		{"closed head still hidden", "<head><title>t</title></head><p>a</p>", "a\n"},
		{"title hidden in an unclosed head", "<head><title>hidden</title><p>shown</p>", "shown\n"},
		{"text ends the head", "<html><head><meta charset=utf-8>Hello world</html>", "Hello world\n"},
		{"text after a title", "<head><title>t</title>Hello <b>x</b>", "Hello x\n"},
		{"text after a style", "<head><style>p{}</style>Hello there<br>bye", "Hello there\nbye\n"},
		{"title outside head", "<html><title>News</title><p>Hi</p>", "Hi\n"},
		{"whitespace between head elements", "<head>\n <title>t</title>\n <style>p{}</style>\n </head><p>a</p>", "a\n"},
		{"other hidden elements in head", "<head><noscript><link href=x></noscript><noframes>f</noframes><template><p>t</p></template></head><p>a</p>", "a\n"},
		{"self-closing title", "<svg><title/></svg><p>a</p>", "a\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := htmlToText(tc.in); got != tc.want {
				t.Fatalf("htmlToText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A caller can only warn about a spoofed sender or a phishing mail when the
// header row says what Proton's server found.
func TestHeaderRowNamesTheSenderChecks(t *testing.T) {
	cases := []struct {
		name  string
		flags proton.MessageFlag
		want  []string
	}{
		{"nothing found", proton.MessageFlagReceived | proton.MessageFlagE2E | proton.MessageFlagOpened, []string{}},
		{"authenticated", proton.MessageFlagReceived | proton.MessageFlagDMARCPass, []string{"dmarc_pass"}},
		{"spoofed sender", proton.MessageFlagReceived | proton.MessageFlagDMARCFail | proton.MessageFlagDKIMFail | proton.MessageFlagSPFFail,
			[]string{"spf_fail", "dkim_fail", "dmarc_fail"}},
		{"flagged as phishing", proton.MessageFlagReceived | proton.MessageFlagPhishingAuto, []string{"phishing_auto"}},
		{"phishing the user called legitimate", proton.MessageFlagPhishingAuto | proton.MessageFlagHamManual, []string{"ham_manual", "phishing_auto"}},
		{"reported by the user", proton.MessageFlagPhishingManual, []string{"phishing_manual"}},
		{"spam is in the labels, not here", proton.MessageFlagSpamAuto | proton.MessageFlagSpamManual, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := headerRow(proton.MessageMetadata{Flags: tc.flags})["sender_checks"].([]string)
			if !ok || got == nil || !slices.Equal(got, tc.want) {
				t.Fatalf("sender_checks = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestHeaderValueMatchesNamesCaseInsensitivelyAndSkipsEmptyRows(t *testing.T) {
	headers := proton.Headers{Values: map[string][]string{
		"Content-Id":  {"<logo@example.com>", "<second@example.com>"},
		"X-Empty":     {},
		"X-Only-Case": {"kept"},
	}}
	cases := []struct {
		name, header, want string
	}{
		{"exact case", "Content-Id", "<logo@example.com>"},
		{"lower case", "content-id", "<logo@example.com>"},
		{"upper case", "CONTENT-ID", "<logo@example.com>"},
		{"first value only", "content-id", "<logo@example.com>"},
		{"header with no values", "x-empty", ""},
		{"absent header", "x-missing", ""},
		{"other header is not mixed in", "x-only-case", "kept"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := headerValue(headers, tc.header); got != tc.want {
				t.Fatalf("headerValue(%q) = %q, want %q", tc.header, got, tc.want)
			}
		})
	}
	if got := headerValue(proton.Headers{}, "content-id"); got != "" {
		t.Fatalf("headerValue on zero Headers = %q, want empty", got)
	}
}
