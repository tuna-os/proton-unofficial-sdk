package protonsdk

import (
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

func TestCanonicalAddress(t *testing.T) {
	for in, want := range map[string]string{
		"Alice@Example.ORG":         "alice@example.org",
		"  alice@example.org \t":    "alice@example.org",
		"mailto:Alice@example.org":  "alice@example.org",
		"MAILTO:alice@example.org":  "alice@example.org",
		"mailto:a":                  "a",
		"mailto:":                   "mailto:",
		"mailto":                    "mailto",
		"":                          "",
		"xmailto:alice@example.org": "xmailto:alice@example.org",
	} {
		if got := canonicalAddress(in); got != want {
			t.Errorf("canonicalAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSignatureCheckResult(t *testing.T) {
	line := func(name string) []contentLine { return []contentLine{{name: name, value: "x"}} }
	type part struct {
		result string
		lines  []contentLine
	}
	cases := []struct {
		name     string
		parts    []part
		want     string
		unsigned []string
	}{
		{"nothing at all", nil, signatureMissing, []string{}},
		{"verified", []part{{signatureVerified, line("FN")}}, signatureVerified, []string{}},
		{"other signer", []part{{signatureOther, line("FN")}}, signatureOther, []string{}},
		{"verified beside another signer", []part{{signatureVerified, line("FN")}, {signatureOther, line("TEL")}}, signatureOther, []string{}},
		{"an unsigned property spoils a verified card", []part{{signatureVerified, line("FN")}, {signatureMissing, line("TEL")}}, signatureMissing, []string{"TEL"}},
		{"an unsigned property spoils another signer too", []part{{signatureOther, line("FN")}, {signatureMissing, line("TEL")}}, signatureMissing, []string{"TEL"}},
		{"harmless unsigned properties do not", []part{{signatureVerified, line("FN")}, {signatureMissing, line("UID")}}, signatureVerified, []string{"UID"}},
		{"an unsigned part without lines is nothing to hold against it", []part{{signatureVerified, line("FN")}, {signatureMissing, nil}}, signatureVerified, []string{}},
		{"an unsigned part alone", []part{{signatureMissing, line("TEL")}}, signatureMissing, []string{"TEL"}},
		{"invalid beats everything", []part{{signatureVerified, line("FN")}, {signatureInvalid, line("UID")}}, signatureInvalid, []string{"UID"}},
		{"invalid with no lines", []part{{signatureInvalid, nil}}, signatureInvalid, []string{}},
		{"unsigned names are listed once and sorted", []part{{signatureMissing, []contentLine{{name: "TEL"}, {name: "ADR"}, {name: "TEL"}, {name: ""}}}}, signatureMissing, []string{"ADR", "TEL"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var check signatureCheck
			for _, p := range tc.parts {
				check.add(p.result, p.lines, []string{"UID", "DTSTAMP"})
			}
			got, unsigned := check.result()
			if got != tc.want || !slices.Equal(unsigned, tc.unsigned) || unsigned == nil {
				t.Errorf("result = %s %#v, want %s %#v", got, unsigned, tc.want, tc.unsigned)
			}
		})
	}
}

func TestVerifyText(t *testing.T) {
	ring := newRing(t, "alice@example.org")
	other := newRing(t, "mallory@example.org")
	const text = "BEGIN:VCARD\r\nFN:Ada \r\nEND:VCARD"
	signed := signedBy(t, ring, text)

	bytesSignature := func(text string) string {
		signature, err := ring.SignDetached(crypto.NewPlainMessage([]byte(text)))
		if err != nil {
			t.Fatal(err)
		}
		armored, err := signature.GetArmored()
		if err != nil {
			t.Fatal(err)
		}
		return armored
	}

	cases := []struct {
		name      string
		ring      *crypto.KeyRing
		text, sig string
		want      string
	}{
		{"signed by the ring", ring, text, signed, signatureVerified},
		{"signed over the bytes", ring, text, bytesSignature(text), signatureVerified},
		{"signed without white space at the line ends", ring, text, signedBy(t, ring, trimLineEnds(text)), signatureVerified},
		{"text changed after signing", ring, text + "X", signed, signatureInvalid},
		{"signed by another key", ring, text, signedBy(t, other, text), signatureInvalid},
		{"no key to check against", nil, text, signed, signatureInvalid},
		{"no signature", ring, text, "", signatureMissing},
		{"a blank signature", ring, text, " \r\n\t", signatureMissing},
		{"a signature that is no signature", ring, text, "not armored", signatureInvalid},
	}
	for _, tc := range cases {
		if got := verifyText(tc.ring, tc.text, tc.sig); got != tc.want {
			t.Errorf("%s: verifyText = %s, want %s", tc.name, got, tc.want)
		}
	}
	// A key ring the library cannot use must not take the caller down.
	if got := verifyText(&crypto.KeyRing{}, text, signed); got != signatureInvalid {
		t.Errorf("an empty key ring = %s", got)
	}
}

func TestTrimLineEnds(t *testing.T) {
	if got := trimLineEnds("a \t\r\nb  \n c\t"); got != "a\nb\n c" {
		t.Errorf("trimLineEnds = %q", got)
	}
	if got := trimLineEnds(strings.Repeat(" ", 3)); got != "" {
		t.Errorf("trimLineEnds of blanks = %q", got)
	}
}
