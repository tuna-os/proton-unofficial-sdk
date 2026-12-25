package protonsdk

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// maxFuzzInput bounds the fuzzed input, well above validID's 512-byte limit.
const maxFuzzInput = 4096

func FuzzDecodeStrict(f *testing.F) {
	for _, seed := range []string{
		"", " ", "{}", " {} \t\r\n", "{} {}", "{}]", "{}}", "{}x", "{}\x00", "null", "null null", "[]", `"a/b"`, "..", "{",
		`{"version":2,"op":"x","id":"a","ids":["b"],"is_read":true}`, `{"unknown":1}`, `{"version":"2"}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxFuzzInput {
			t.Skip()
		}
		var params struct {
			envelopeFields
			ID     *string  `json:"id"`
			IDs    []string `json:"ids"`
			IsRead *bool    `json:"is_read"`
		}
		if !decodeStrict(raw, &params) {
			return
		}
		// json.Valid holds only for one value with nothing but whitespace around it.
		if !json.Valid(raw) {
			t.Fatalf("accepted trailing data: %q", raw)
		}
	})
}

func FuzzValidID(f *testing.F) {
	for _, seed := range []string{
		"", "0", "10", "abc-DEF_123==", "{}", "{} {}", "{}]", "null", "a/b", "..", ".", "a b", "a\x00", "a\n", "a%2F", "a?b", "a#b", "é",
		strings.Repeat("a", 512), strings.Repeat("a", 513),
	} {
		f.Add(seed)
	}
	allowed := regexp.MustCompile(`\A[A-Za-z0-9_=-]+\z`)
	f.Fuzz(func(t *testing.T, id string) {
		if len(id) > maxFuzzInput {
			t.Skip()
		}
		if validID(id) && (len(id) > 512 || !allowed.MatchString(id)) {
			t.Fatalf("accepted %q", id)
		}
	})
}
