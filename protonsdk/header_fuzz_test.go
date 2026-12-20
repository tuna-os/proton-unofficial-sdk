package protonsdk

import (
	"strings"
	"testing"
	"unicode"
)

func hasCRLFNUL(s string) bool { return strings.ContainsAny(s, "\r\n\x00") }

func FuzzReferenceIDs(f *testing.F) {
	for _, seed := range []string{
		"", "a@b", "<a@b>", "<a@b> <c@d>", "<a@b><c@d>", " <a@b>\t\r\n<c@d> ",
		"<a b@c>", "<a@b", "a@b>", "x <a@b>", "<>", "<<a@b>>", "a b c", "<a@b>\x00", "<\xff@b>",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		ids, ok := referenceIDs(value)
		if !ok {
			return
		}
		// Re-parsing the accepted ids, space-joined, must give the same ids.
		again, ok := referenceIDs(strings.Join(ids, " "))
		if !ok || strings.Join(again, "\x01") != strings.Join(ids, "\x01") {
			t.Fatalf("not stable: %q -> %q -> %q (%v)", value, ids, again, ok)
		}
		for _, id := range ids {
			if id == "" {
				t.Fatalf("empty id from %q", value)
			}
		}
		// Whatever threadingOf accepts is clean and bounded.
		th, ok := threadingOf(nil, &value, nil)
		if !ok {
			return
		}
		for _, c := range th.candidates {
			if hasCRLFNUL(c) || len(c) > maxMessageIDBytes || len(th.candidates) > maxParentLookups {
				t.Fatalf("bad candidate %q from %q", c, value)
			}
		}
	})
}

func FuzzBareMessageID(f *testing.F) {
	for _, seed := range []string{
		"", "<a@b>", "a@b", " <a@b> ", "<>", "<<a@b>>", "a b", "a<b", "no-at-sign",
		"<a@b>\r\n", "a\x00b", "é@b", strings.Repeat("a", maxMessageIDBytes),
		strings.Repeat("a", maxMessageIDBytes+1),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		id, ok := bareMessageID(value)
		if !ok {
			return
		}
		if id == "" || len(id) > maxMessageIDBytes || hasCRLFNUL(id) {
			t.Fatalf("bad id %q from %q", id, value)
		}
		for i := range len(id) {
			if c := id[i]; c <= ' ' || c > '~' {
				t.Fatalf("non-printable byte in %q from %q", id, value)
			}
		}
		again, ok := bareMessageID(id)
		if !ok || again != id {
			// Only an id that itself looked bracketed could change; brackets are refused.
			t.Fatalf("not stable: %q -> %q -> %q (%v)", value, id, again, ok)
		}
	})
}

func FuzzValidAddress(f *testing.F) {
	for _, seed := range []string{
		"", "a@b", "a@b.c", "@b", "a@", "a@@b", "a@b@c", "a b@c", "a@b\n", "a\x00@b", "a\r@b", "é@ü.de", " @b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if !validAddress(value) {
			return
		}
		if hasCRLFNUL(value) || strings.Count(value, "@") != 1 {
			t.Fatalf("accepted %q", value)
		}
		if strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			t.Fatalf("accepted whitespace or control in %q", value)
		}
		if !validAddress(value) {
			t.Fatalf("not stable: %q", value)
		}
	})
}

func FuzzHeaderSafeValue(f *testing.F) {
	for _, seed := range []string{
		"", "token", "abc-DEF_123", "a b", "a\r\nb", "a\x00", "é", "~", "\x7f",
		strings.Repeat("a", maxHVTokenBytes), strings.Repeat("a", maxHVTokenBytes+1),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if !headerSafeValue(value) {
			return
		}
		if value == "" || len(value) > maxHVTokenBytes || hasCRLFNUL(value) || strings.ContainsAny(value, " \t\x7f") {
			t.Fatalf("accepted %q", value)
		}
		if !headerSafeValue(value) {
			t.Fatalf("not stable: %q", value)
		}
	})
}

func FuzzCriterion(f *testing.F) {
	for _, seed := range []string{"", " ", "invoice", "  padded  ", "a\nb", "a\x00", "é", strings.Repeat("x", maxCriterion), strings.Repeat("x", maxCriterion+1)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		got, ok := criterion(value)
		if !ok {
			return
		}
		if got == "" || hasCRLFNUL(got) || got != strings.TrimSpace(got) {
			t.Fatalf("bad criterion %q from %q", got, value)
		}
		again, ok := criterion(got)
		if !ok || again != got {
			t.Fatalf("not stable: %q -> %q -> %q", value, got, again)
		}
	})
}
