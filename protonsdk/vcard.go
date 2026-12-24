package protonsdk

// Contact cards. Proton keeps a contact as up to three vCards: one in clear
// text (contact groups, which its server reads), one signed (what mail is
// addressed and encrypted by) and one encrypted and signed (the rest). The
// split and its field lists are ported from Proton's web client
// (packages/shared/lib/contacts/{constants,encrypt}.ts, GPL-3.0). Unlike the
// web client, a card is never rebuilt from parsed values: lines pass through
// as they were written.

import (
	"crypto/rand"
	"errors"
	"slices"
	"strconv"
	"strings"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// What a signature check found, in replies.
const (
	// The account's own keys signed everything that matters.
	signatureVerified = "verified"
	// Every signature fits, but at least one is by someone else's key.
	signatureOther = "other_signer"
	// Something is not signed at all.
	signatureMissing = "missing"
	// A signature does not fit the content.
	signatureInvalid = "invalid"
)

// maxContactBytes bounds one contact as a vCard, photo included.
const maxContactBytes = 1024 * 1024

var (
	errNotVCard    = errors.New("not a single vCard")
	errNoIdentity  = errors.New("the vCard has neither a name nor an address")
	errOtherUID    = errors.New("the vCard is of another contact")
	errBrokenPGP   = errors.New("the PGP message cannot be read")
	errKeysMissing = errors.New("the account has no usable key")
)

// clearFields may be in a card nobody signed: contact groups and the
// housekeeping of the format. The UID there is a copy.
var clearFields = []string{"VERSION", "PRODID", "CATEGORIES", "UID"}

// editableFields are the properties of RFC 6350 a caller is taken to
// understand: one that is absent from a changed vCard was removed. Any other
// property is kept unless the caller sends its own. KEY is deliberately not
// here: it pins the key mail to the contact is encrypted to.
var editableFields = []string{
	"ADR", "ANNIVERSARY", "BDAY", "CALADRURI", "CALURI", "CATEGORIES", "CLIENTPIDMAP", "EMAIL",
	"FBURL", "FN", "GENDER", "GEO", "IMPP", "KIND", "LANG", "LOGO", "MEMBER", "N", "NICKNAME", "NOTE",
	"ORG", "PHOTO", "PRODID", "RELATED", "REV", "ROLE", "SOUND", "SOURCE", "TEL", "TITLE", "TZ", "UID",
	"URL", "VERSION", "XML",
}

// isKeySetting: the pinned key and the encryption settings of an address.
func isKeySetting(name string) bool {
	return name == "KEY" || strings.HasPrefix(name, "X-PM-")
}

// parseVCard returns the properties of a text holding exactly one vCard,
// without its BEGIN, END and VERSION lines. Lines that are no properties
// are among them, marked as broken.
func parseVCard(text string) (lines []contentLine, version string, err error) {
	all, ok := splitContentLines(text)
	if !ok || len(all) < 2 || !isMark(all[0], "BEGIN", "VCARD") || !isMark(all[len(all)-1], "END", "VCARD") {
		return nil, "", errNotVCard
	}
	for _, line := range all[1 : len(all)-1] {
		name := line.name
		if line.broken && name == "" {
			// A mark without its colon is no property to pass on either.
			name, _, _ = strings.Cut(line.params, ";")
			name = strings.ToUpper(strings.TrimSpace(name))
		}
		switch name {
		case "BEGIN", "END":
			return nil, "", errNotVCard
		case "VERSION":
			version = strings.TrimSpace(line.value)
		default:
			lines = append(lines, line)
		}
	}
	return lines, version, nil
}

func isMark(line contentLine, name, value string) bool {
	return line.group == "" && line.name == name && line.params == "" && strings.EqualFold(strings.TrimSpace(line.value), value)
}

// formatVCard is a vCard to be signed.
func formatVCard(version string, lines []contentLine) string {
	return joinVCard(version, lines, writeContentLine)
}

// repeatVCard is a vCard to be read: every line as the cards hold it, white
// space at its end included.
func repeatVCard(version string, lines []contentLine) string {
	return joinVCard(version, lines, func(out *strings.Builder, line contentLine) {
		if raw := line.verbatim(); raw != "" {
			out.WriteString(raw + "\r\n")
			return
		}
		writeContentLine(out, line)
	})
}

func joinVCard(version string, lines []contentLine, write func(*strings.Builder, contentLine)) string {
	if version != "3.0" {
		version = "4.0"
	}
	var out strings.Builder
	out.WriteString("BEGIN:VCARD\r\nVERSION:" + version + "\r\n")
	for _, line := range lines {
		write(&out, line)
	}
	out.WriteString("END:VCARD\r\n")
	return out.String()
}

// openContact is a contact with its cards decrypted, checked and joined.
type openContact struct {
	version   string
	lines     []contentLine
	signature string
	// unsigned names the properties no valid signature covers, unverified
	// has their lines.
	unsigned   []string
	unverified []contentLine
	// code says why part of the contact could not be read.
	code string
}

func (c *openContact) vcard() string { return repeatVCard(c.version, c.lines) }

// unverifiedVCard is nil when a valid signature covers everything.
func (c *openContact) unverifiedVCard() any {
	if len(c.unverified) == 0 {
		return nil
	}
	return repeatVCard(c.version, c.unverified)
}

func (c *openContact) first(name string) string {
	for _, line := range c.lines {
		if line.name == name {
			return strings.TrimSpace(line.value)
		}
	}
	return ""
}

// openCards decrypts and checks the cards with the account's user keys and
// joins what they hold into one vCard. A card that cannot be read or whose
// signature is wrong never hides the contact: the reply says so instead.
func openCards(cards []*proton.Card, userKR *crypto.KeyRing) openContact {
	contact := openContact{version: "4.0"}
	var check signatureCheck
	seen := map[string]bool{}
	size := 0
	// Signed content first: a property that may be there only once is taken
	// from the first card that has it.
	for _, wantSigned := range []bool{true, false} {
		for _, card := range cards {
			if card == nil || (card.Type&proton.CardTypeSigned != 0) != wantSigned {
				continue
			}
			text := card.Data
			if card.Type&proton.CardTypeEncrypted != 0 {
				var err error
				if text, err = decryptText(userKR, card.Data); err != nil {
					contact.code = "decryption_failed"
					continue
				}
			}
			result := signatureMissing
			if wantSigned {
				result = verifyText(userKR, text, card.Signature)
			}
			if size += len(text); size > maxContactBytes {
				contact.code = "contact_too_large"
				break
			}
			lines, version, err := parseVCard(text)
			if err != nil {
				contact.code = "content_invalid"
				check.add(result, nil, nil)
				check.missing = check.missing || result == signatureMissing
				continue
			}
			if version == "3.0" && len(contact.lines) == 0 {
				contact.version = version
			}
			check.add(result, lines, clearFields)
			if result != signatureVerified {
				contact.unverified = append(contact.unverified, lines...)
			}
			for _, line := range lines {
				if slices.Contains([]string{"UID", "PRODID", "FN"}, line.name) {
					if seen[line.name] && (line.name != "FN" || result != signatureVerified) {
						continue
					}
					seen[line.name] = true
				}
				contact.lines = append(contact.lines, line)
			}
		}
	}
	contact.signature, contact.unsigned = check.result()
	return contact
}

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

// The library may panic on input it does not expect. One broken contact must
// not cost the others.
func decryptText(ring *crypto.KeyRing, armored string) (text string, err error) {
	defer func() {
		if recover() != nil {
			text, err = "", errBrokenPGP
		}
	}()
	message, err := crypto.NewPGPMessageFromArmored(armored)
	if err != nil {
		return "", err
	}
	plain, err := ring.Decrypt(message, nil, crypto.GetUnixTime())
	if err != nil {
		return "", err
	}
	return string(plain.GetBinary()), nil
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

// sealCards writes a contact as the cards Proton's clients keep it in.
func sealCards(lines []contentLine, version string, userKR *crypto.KeyRing) ([]*proton.Card, error) {
	// Proton's clients encrypt and sign with the primary user key alone.
	key, err := userKR.FirstKey()
	if err != nil || key.CountEntities() == 0 {
		return nil, errKeysMissing
	}
	var clear, signed, encrypted []contentLine
	hasGroups := slices.ContainsFunc(lines, func(line contentLine) bool { return line.name == "CATEGORIES" })
	for _, line := range lines {
		switch {
		case line.name == "CATEGORIES":
			clear = append(clear, line)
		case line.name == "PRODID":
			signed = append(signed, line)
			if hasGroups {
				clear = append(clear, line)
			}
		case line.name == "FN" || line.name == "UID" || line.name == "EMAIL" || isKeySetting(line.name):
			signed = append(signed, line)
		default:
			encrypted = append(encrypted, line)
		}
	}
	var cards []*proton.Card
	if len(encrypted) > 0 {
		card, err := sealCard(proton.CardTypeEncrypted|proton.CardTypeSigned, formatVCard(version, encrypted), key)
		if err != nil {
			return nil, err
		}
		cards = append(cards, card)
	}
	card, err := sealCard(proton.CardTypeSigned, formatVCard(version, signed), key)
	if err != nil {
		return nil, err
	}
	cards = append(cards, card)
	if hasGroups {
		cards = append(cards, &proton.Card{Type: proton.CardTypeClear, Data: formatVCard(version, clear)})
	}
	return cards, nil
}

func sealCard(kind proton.CardType, text string, key *crypto.KeyRing) (*proton.Card, error) {
	message := crypto.NewPlainMessageFromString(text)
	signature, err := key.SignDetached(message)
	if err != nil {
		return nil, err
	}
	card := &proton.Card{Type: kind, Data: text}
	if card.Signature, err = signature.GetArmored(); err != nil {
		return nil, err
	}
	if kind&proton.CardTypeEncrypted != 0 {
		sealed, err := key.Encrypt(message, nil)
		if err != nil {
			return nil, err
		}
		if card.Data, err = sealed.GetArmored(); err != nil {
			return nil, err
		}
	}
	return card, nil
}

// mergeVCard is the contact to store: what the caller sent, plus what the
// stored contact has that the caller cannot be taken to have removed.
// stored is nil for a new contact.
//
// A property outside editableFields that the caller left out is kept. For
// the settings of an address, the pinned key first of all, that holds as
// long as the address is still there; a removed address takes its settings
// with it, as in Proton's own clients. To change such a property the caller
// sends it, in the group of the address it is about.
func mergeVCard(sent, stored []contentLine) ([]contentLine, error) {
	storedRaw := map[string]bool{}
	storedBroken := map[string]bool{}
	for _, line := range stored {
		storedRaw[line.raw] = true
		if line.broken {
			storedBroken[line.String()] = true
		}
	}
	sent = slices.Clone(sent)
	for i, line := range sent {
		// A broken line may come back as it was handed out: the stored one
		// is kept. New ones are not taken.
		if line.broken && !storedBroken[line.String()] {
			return nil, errNotVCard
		}
		if line.isLong() && !storedRaw[line.raw] {
			sent[i].raw = ""
		}
	}
	sent = slices.DeleteFunc(sent, func(line contentLine) bool {
		return line.broken || strings.TrimSpace(line.value) == "" || line.name == "EMAIL" && canonicalAddress(line.value) == ""
	})
	storedUID, sentUID := valueOf(stored, "UID"), valueOf(sent, "UID")
	if storedUID != "" && sentUID != "" && storedUID != sentUID {
		return nil, errOtherUID
	}

	storedGroups := map[string]string{} // address → group
	taken := map[string]bool{}          // groups of the stored contact
	addressGroups := map[string]bool{}  // those of them that hold an address
	for _, line := range stored {
		taken[line.group] = true
		if line.name == "EMAIL" {
			addressGroups[line.group] = true
			if address := canonicalAddress(line.value); storedGroups[address] == "" {
				storedGroups[address] = line.group
			}
		}
	}
	for _, line := range sent {
		taken[line.group] = true
	}
	fresh := func() string {
		for i := 1; ; i++ {
			if group := "item" + strconv.Itoa(i); !taken[group] {
				taken[group] = true
				return group
			}
		}
	}

	// Every address gets a group of its own: the one the stored contact has
	// it in, so that its settings still find it, or else the caller's.
	groups := map[string]string{} // the caller's group → the one written
	emails := map[int]string{}    // index in sent → group
	used := map[string]bool{}
	kept := map[string]bool{}         // groups of stored addresses that stay
	sharedWith := map[string]string{} // a new group → the stored one it comes from
	for i, line := range sent {
		if line.name != "EMAIL" {
			continue
		}
		group, isStored := storedGroups[canonicalAddress(line.value)]
		switch {
		case isStored && !used[group]:
			kept[group] = true
		case line.group != "" && !used[line.group] && !addressGroups[line.group] && groups[line.group] == "":
			group = line.group
		default:
			group = fresh()
		}
		if from, wasStored := storedGroups[canonicalAddress(line.value)]; wasStored && from != group {
			// Two stored addresses shared one group and so its settings.
			sharedWith[group] = from
		}
		used[group] = group != ""
		emails[i] = group
		if _, mapped := groups[line.group]; !mapped && line.group != "" {
			groups[line.group] = group
		}
	}
	for _, line := range sent {
		if _, mapped := groups[line.group]; mapped || line.group == "" {
			continue
		}
		if used[line.group] || addressGroups[line.group] {
			groups[line.group] = fresh()
		} else {
			groups[line.group] = line.group
		}
	}

	var out []contentLine
	present := map[[2]string]bool{} // group, name
	presentGroups := map[string]bool{"": true}
	for i, line := range sent {
		if line.name == "UID" {
			continue
		}
		if group, ok := emails[i]; ok {
			line.group = group
		} else {
			line.group = groups[line.group]
		}
		present[[2]string{line.group, line.name}] = true
		presentGroups[line.group] = true
		out = append(out, line)
	}
	// A label such as X-ABLABEL goes when everything it was the label of is
	// gone; a group of nothing but unknown properties stays.
	describes := map[string]bool{}
	for _, line := range stored {
		if line.group != "" && slices.Contains(editableFields, line.name) {
			describes[line.group] = true
		}
	}
	for _, line := range stored {
		if slices.Contains(editableFields, line.name) || present[[2]string{line.group, line.name}] {
			continue
		}
		if addressGroups[line.group] && line.group != "" && !kept[line.group] {
			continue
		}
		if describes[line.group] && !presentGroups[line.group] {
			continue
		}
		out = append(out, line)
	}
	for group, from := range sharedWith {
		for _, line := range stored {
			if line.group == from && isKeySetting(line.name) && !present[[2]string{group, line.name}] {
				line.group = group
				out = append(out, line)
			}
		}
	}

	uid := storedUID
	if uid == "" {
		uid = sentUID
	}
	if uid == "" {
		uid = "proton-unofficial-sdk-" + rand.Text()
	}
	head := []contentLine{{name: "UID", value: uid}}
	if valueOf(out, "FN") == "" {
		name := nameFrom(valueOf(out, "N"))
		if name == "" {
			name = escapeValue(canonicalAddress(valueOf(out, "EMAIL")))
		}
		if name == "" {
			name = valueOf(out, "ORG")
			name, _, _ = strings.Cut(name, ";")
		}
		if name == "" {
			return nil, errNoIdentity
		}
		head = append(head, contentLine{name: "FN", value: name})
	}
	return append(head, out...), nil
}

func valueOf(lines []contentLine, name string) string {
	for _, line := range lines {
		if line.name == name {
			return strings.TrimSpace(line.value)
		}
	}
	return ""
}

// canonicalAddress is the form addresses are compared in.
func canonicalAddress(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 7 && strings.EqualFold(value[:7], "mailto:") {
		value = value[7:]
	}
	return strings.ToLower(value)
}

// nameFrom is a display name out of the N property: given, then family name.
func nameFrom(n string) string {
	parts := splitEscaped(n, ';')
	if len(parts) < 2 {
		return strings.TrimSpace(n)
	}
	return strings.TrimSpace(strings.TrimSpace(parts[1]) + " " + strings.TrimSpace(parts[0]))
}

// splitEscaped splits at separators no backslash precedes.
func splitEscaped(value string, separator byte) []string {
	var parts []string
	start := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case separator:
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	return append(parts, value[start:])
}

var valueEscaper = strings.NewReplacer(`\`, `\\`, ",", `\,`, ";", `\;`, "\n", `\n`)

func escapeValue(value string) string { return valueEscaper.Replace(value) }
