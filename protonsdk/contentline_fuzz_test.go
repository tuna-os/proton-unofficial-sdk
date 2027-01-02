package protonsdk

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	proton "github.com/ProtonMail/go-proton-api"
)

// checkLines: whatever was accepted is written so that it reads back the
// same, in lines no longer than the format allows where they can be folded.
func checkLines(t *testing.T, lines []contentLine) {
	t.Helper()
	var out strings.Builder
	for _, line := range lines {
		writeContentLine(&out, line)
	}
	text := out.String()
	if !utf8.ValidString(text) || strings.ContainsAny(strings.ReplaceAll(text, "\r\n", ""), "\r\n\x00") {
		t.Fatalf("broken text %q", text)
	}
	if trimLineEnds(text) != strings.ReplaceAll(text, "\r\n", "\n") {
		t.Fatalf("a line ends in white space: %q", text)
	}
	again, ok := splitContentLines(text)
	if !ok || len(again) != len(lines) {
		t.Fatalf("%q does not read back: %v", text, again)
	}
	for i, line := range lines {
		if again[i].String() != strings.TrimRight(line.String(), " \t") {
			t.Fatalf("%q reads back as %q", line, again[i])
		}
	}
}

func TestSplitContentLines(t *testing.T) {
	for _, test := range []struct {
		input   string
		want    []string
		wantRaw []string
	}{
		{input: "A:b\n\n c:d", want: []string{"A:b", "C:d"}},
		{input: "A:b\r\n\r\n  c", want: []string{"A:b", "c"}},
		{input: "A:b\r\n \r\n c:d", want: []string{"A:bc:d"}},
		{input: "A:b\r\n c\r\n \r\n d", want: []string{"A:bcd"}},
		{input: "A:b\r\n\t\r\n\tc", want: []string{"A:bc"}},
		{input: "A:b\n \n", want: []string{"A:b"}, wantRaw: []string{"A:b\r\n "}},
	} {
		lines, ok := splitContentLines(test.input)
		if !ok {
			t.Fatalf("splitContentLines(%q) failed", test.input)
		}
		got := make([]string, len(lines))
		for i, line := range lines {
			got[i] = line.String()
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("splitContentLines(%q) = %q, want %q", test.input, got, test.want)
		}
		if test.wantRaw != nil {
			raw := make([]string, len(lines))
			for i, line := range lines {
				raw[i] = line.raw
			}
			if !slices.Equal(raw, test.wantRaw) {
				t.Errorf("splitContentLines(%q) raw = %q, want %q", test.input, raw, test.wantRaw)
			}
		}
	}
}

func FuzzContentLines(f *testing.F) {
	for _, seed := range []string{
		"", "FN:Ada", "item1.EMAIL;PREF=1:a@example.org", "A;B=\"x:y\";C=d:v\r\n  folded\r\n", "NOTE:" + strings.Repeat("é ", 100),
		"X:" + strings.Repeat(" ", 200) + "x", ":", ";:", "A;\":", "a.b.C:d", "A:\x00\x7f\xff", " A:b", " a:", "A:b\n\x00 c:d", "A:b\n\tc",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		lines, ok := splitContentLines(text)
		if !ok {
			return
		}
		checkLines(t, lines)
		for _, line := range lines {
			// What is repeated says the same as what was read.
			if raw := line.verbatim(); raw != "" {
				again, ok := splitContentLines(raw)
				if !ok || len(again) != 1 || again[0] != line || !strings.Contains(strings.ReplaceAll(text, "\r\n", "\n"), strings.ReplaceAll(raw, "\r\n", "\n")) {
					t.Fatalf("%q is repeated as %q", line, raw)
				}
			}
		}
		for _, line := range lines {
			if line.withParam("X-PM-TOKEN", "").param("X-PM-TOKEN") != "" {
				t.Fatalf("a removed parameter is still in %q", line)
			}
		}
	})
}

func FuzzMergeVCard(f *testing.F) {
	stored := card("UID:u", "FN:A", "item1.EMAIL:a@example.org", "item1.KEY:pin", "item1.X-PM-ENCRYPT:true", "X-OTHER:x")
	f.Add(stored, stored)
	f.Add(card("FN:B", "item1.EMAIL:b@example.org", "item2.EMAIL:A@Example.org"), stored)
	f.Add(card("EMAIL:a@example.org", "EMAIL:a@example.org"), card("UID:u", "EMAIL:a@example.org", "g.EMAIL:b@example.org", "KEY:x", "g.KEY:y"))
	f.Fuzz(func(t *testing.T, sentText, storedText string) {
		sent, _, err := parseVCard(sentText)
		if err != nil {
			return
		}
		stored, _, err := parseVCard(storedText)
		if err != nil {
			return
		}
		merged, err := mergeVCard(sent, stored)
		if err != nil {
			return
		}
		checkLines(t, merged)
		if valueOf(merged, "FN") == "" || valueOf(merged, "UID") == "" {
			t.Fatalf("no FN or UID in %q", merged)
		}
		// The first pin of an address that stays is never lost by omission.
		if slices.ContainsFunc(sent, func(l contentLine) bool { return l.name == "KEY" }) {
			return
		}
		for _, email := range stored {
			address := canonicalAddress(email.value)
			if email.name != "EMAIL" || address == "" || !hasKey(stored, email.group) {
				continue
			}
			first := slices.IndexFunc(stored, func(l contentLine) bool { return l.name == "EMAIL" && canonicalAddress(l.value) == address })
			at := slices.IndexFunc(merged, func(l contentLine) bool { return l.name == "EMAIL" && canonicalAddress(l.value) == address })
			if at >= 0 && stored[first].group == email.group && !hasKey(merged, merged[at].group) {
				t.Fatalf("the pin of %q is lost: %q + %q = %q", address, sent, stored, merged)
			}
		}
	})
}

func hasKey(lines []contentLine, group string) bool {
	return slices.ContainsFunc(lines, func(l contentLine) bool { return l.name == "KEY" && l.group == group })
}

func FuzzCalendarEvent(f *testing.F) {
	f.Add(vevent("UID:u", "DTSTART:20261224T190000Z", "BEGIN:VALARM", "TRIGGER:-PT5M", "END:VALARM"), vevent("SUMMARY:x"), "-PT15M")
	f.Add("BEGIN:VEVENT\nBEGIN:X\nBEGIN:VALARM\nEND:X\nEND:X\nDTSTART:1\nEND:VEVENT", "END:VEVENT", "PT1H\r\nX:y")
	f.Fuzz(func(t *testing.T, shared, own, trigger string) {
		opened := openCalendarEvent(&rawEvent{
			SharedEvents:   []proton.CalendarEventPart{{Data: shared}},
			CalendarEvents: []proton.CalendarEventPart{{Data: own}},
		}, nil, nil, nil, []rawNotification{{Type: notificationDevice, Trigger: trigger}})
		if opened.signature != signatureMissing {
			t.Fatalf("unsigned parts count as %s", opened.signature)
		}
		if !opened.hasContent {
			return
		}
		lines, _, ok := parseContentLines(opened.ical)
		if !ok {
			t.Fatal("too many lines")
		}
		checkLines(t, lines)
		depth := 0
		for i, line := range lines {
			switch line.name {
			case "BEGIN":
				depth++
			case "END":
				depth--
			}
			if depth <= 0 && i != len(lines)-1 || depth > 3 {
				t.Fatalf("unbalanced %q", opened.ical)
			}
		}
		if depth != 0 || strings.Count("\n"+opened.ical, "\nBEGIN:VEVENT") != 1 {
			t.Fatalf("not one event: %q", opened.ical)
		}
	})
}
