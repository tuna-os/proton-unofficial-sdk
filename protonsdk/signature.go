package protonsdk

import (
	"slices"
	"strings"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// The checks of what a signature is worth, and the form addresses are
// compared in, apart from the code that reads cards and events so that
// scripts/mutation.sh can aim at them.

// signatureCheck gathers the results of the parts of one contact or event.
type signatureCheck struct {
	verified, other, missing, invalid bool
	unsigned                          []string
}

// add records one part. A part without a signature counts against the whole
// only when it says more than the harmless properties.
func (c *signatureCheck) add(result string, lines []contentLine, harmless []string) {
	switch result {
	case signatureVerified:
		c.verified = true
		return
	case signatureOther:
		c.other = true
		return
	case signatureInvalid:
		c.invalid = true
	}
	for _, line := range lines {
		if !slices.Contains(harmless, line.name) {
			c.missing = true
		}
		if line.name != "" && !slices.Contains(c.unsigned, line.name) {
			c.unsigned = append(c.unsigned, line.name)
		}
	}
}

func (c *signatureCheck) result() (string, []string) {
	slices.Sort(c.unsigned)
	unsigned := orEmpty(c.unsigned)
	switch {
	case c.invalid:
		return signatureInvalid, unsigned
	case c.missing || !c.verified && !c.other:
		return signatureMissing, unsigned
	case c.other:
		return signatureOther, unsigned
	}
	return signatureVerified, unsigned
}

// verifyText checks a detached signature over text the way Proton's clients
// do: over the bytes, over the text with its line endings made canonical,
// and over the text without white space at the ends of lines, which the web
// client removes before it signs.
func verifyText(ring *crypto.KeyRing, text, armored string) (result string) {
	defer func() {
		if recover() != nil {
			result = signatureInvalid
		}
	}()
	if strings.TrimSpace(armored) == "" {
		return signatureMissing
	}
	signature, err := crypto.NewPGPSignatureFromArmored(armored)
	if err != nil || ring == nil {
		return signatureInvalid
	}
	for _, message := range []*crypto.PlainMessage{
		crypto.NewPlainMessage([]byte(text)),
		crypto.NewPlainMessageFromString(text),
		crypto.NewPlainMessageFromString(trimLineEnds(text)),
	} {
		if ring.VerifyDetached(message, signature, crypto.GetUnixTime()) == nil {
			return signatureVerified
		}
	}
	return signatureInvalid
}

func trimLineEnds(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t\r")
	}
	return strings.Join(lines, "\n")
}

// canonicalAddress is the form addresses are compared in.
func canonicalAddress(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 7 && strings.EqualFold(value[:7], "mailto:") {
		value = value[7:]
	}
	return strings.ToLower(value)
}
