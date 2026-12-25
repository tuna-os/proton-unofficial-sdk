package protonsdk

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/go-resty/resty/v2"
)

// The largest vCard contact_save takes: room for a small photo.
const maxContactBytes = 512 * 1024

type contactSaveParams struct {
	envelopeFields
	sessionRequest
	ID    *string `json:"id"`
	VCard string  `json:"vcard"`
}

type contactDeleteParams struct {
	envelopeFields
	sessionRequest
	IDs []string `json:"ids"`
}

// contactSaveOp creates a contact, or replaces the one id names.
func contactSaveOp(ctx context.Context, raw []byte) envelope {
	var params contactSaveParams
	if !decodeStrict(raw, &params) {
		return failure("invalid_request")
	}
	if params.ID != nil && !validID(*params.ID) {
		return failure("invalid_id")
	}
	properties, ok := contactProperties(params.VCard)
	if !ok {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	session := resume(*params.Session)
	defer session.close()
	id := ""
	if params.ID != nil {
		id = *params.ID
	}
	return session.contactSave(ctx, id, properties)
}

// contactProperty is one property of a vCard: its lines as given, and its
// name (upper case, without the group) and value once unfolded.
type contactProperty struct {
	lines       []string
	name, value string
}

var propertyName = regexp.MustCompile(`^([A-Za-z0-9-]+\.)?[A-Za-z0-9-]+$`)

// contactProperties splits one vCard 4.0 into its properties. It reports
// false for anything else, and for a card without a name in FN.
func contactProperties(text string) ([]contactProperty, bool) {
	if len(text) > maxContactBytes {
		return nil, false
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return nil, false
	}
	// cardProperties drops VERSION, so it is checked here.
	versions := 0
	for _, line := range strings.Split(strings.NewReplacer("\n ", "", "\n\t", "").Replace(text), "\n") {
		if name, value, ok := splitProperty(line); ok && name == "VERSION" {
			if strings.TrimSpace(value) != "4.0" {
				return nil, false
			}
			versions++
		}
	}
	lines, ok := cardProperties(text)
	if !ok || versions != 1 {
		return nil, false
	}
	var properties []contactProperty
	for _, line := range lines {
		if (line[0] == ' ' || line[0] == '\t') && len(properties) > 0 {
			last := &properties[len(properties)-1]
			last.lines = append(last.lines, line)
			continue
		}
		properties = append(properties, contactProperty{lines: []string{line}})
	}
	named := false
	for i := range properties {
		property := &properties[i]
		var ok bool
		property.name, property.value, ok = splitProperty(unfold(property.lines))
		switch {
		case !ok, property.name == "BEGIN", property.name == "END", property.name == "VERSION":
			return nil, false
		case property.name == "FN" && strings.TrimSpace(property.value) != "":
			named = true
		}
	}
	return properties, named
}

func unfold(lines []string) string {
	var whole strings.Builder
	whole.WriteString(lines[0])
	for _, line := range lines[1:] {
		whole.WriteString(line[1:])
	}
	return whole.String()
}

// splitProperty returns an unfolded property's name and value. The value
// starts at the first colon outside a quoted parameter.
func splitProperty(line string) (name, value string, ok bool) {
	quoted := false
	for i, c := range line {
		switch {
		case c == '"':
			quoted = !quoted
		case c == ':' && !quoted:
			name, _, _ = strings.Cut(line[:i], ";")
			if !propertyName.MatchString(name) {
				return "", "", false
			}
			return strings.ToUpper(name[strings.LastIndexByte(name, '.')+1:]), line[i+1:], true
		}
	}
	return "", "", false
}

// The properties Proton's web client keeps readable and signed: what sending
// mail needs to know (packages/shared/lib/contacts/constants.ts).
var signedProperties = []string{
	"FN", "UID", "EMAIL", "KEY", "PRODID", "X-PM-MIMETYPE", "X-PM-ENCRYPT",
	"X-PM-ENCRYPT-UNTRUSTED", "X-PM-SIGN", "X-PM-SCHEME", "X-PM-TLS",
}

// contactCards splits a contact as Proton's web client does (encrypt.ts
// there): a signed card, CATEGORIES in the clear, and the rest signed and
// encrypted, all with the primary user key.
func contactCards(userKR *crypto.KeyRing, properties []contactProperty) (proton.Cards, error) {
	primary, err := userKR.FirstKey()
	if err != nil {
		return nil, err
	}
	var signed, clearLines, private []string
	for _, property := range properties {
		switch {
		case slices.Contains(signedProperties, property.name):
			signed = append(signed, trimmedLines(property.lines)...)
		case property.name == "CATEGORIES":
			clearLines = append(clearLines, property.lines...)
		default:
			private = append(private, property.lines...)
		}
	}
	var cards proton.Cards
	for _, part := range []struct {
		cardType proton.CardType
		lines    []string
	}{
		{proton.CardTypeSigned, signed},
		{proton.CardTypeClear, clearLines},
		{proton.CardTypeEncrypted | proton.CardTypeSigned, private},
	} {
		if len(part.lines) == 0 {
			continue
		}
		text := closeVCard(append([]string{"BEGIN:VCARD", "VERSION:4.0"}, part.lines...)).(string)
		card := &proton.Card{Type: part.cardType, Data: text}
		plain := crypto.NewPlainMessageFromString(text)
		if part.cardType&proton.CardTypeSigned != 0 {
			signature, err := primary.SignDetached(plain)
			if err != nil {
				return nil, err
			}
			if card.Signature, err = signature.GetArmored(); err != nil {
				return nil, err
			}
		}
		if part.cardType&proton.CardTypeEncrypted != 0 {
			message, err := primary.Encrypt(plain, nil)
			if err != nil {
				return nil, err
			}
			if card.Data, err = message.GetArmored(); err != nil {
				return nil, err
			}
		}
		cards = append(cards, card)
	}
	return cards, nil
}

// trimmedLines strips the spaces and tabs that end a property's lines, which
// a signed card is signed without. Where one ends a folded line it is part
// of the value, so that property is unfolded first.
func trimmedLines(lines []string) []string {
	for _, line := range lines[:len(lines)-1] {
		if strings.TrimRight(line, " \t") != line {
			return []string{strings.TrimRight(unfold(lines), " \t")}
		}
	}
	trimmed := make([]string, len(lines))
	for i, line := range lines {
		trimmed[i] = strings.TrimRight(line, " \t")
	}
	// A fold of nothing but whitespace would leave an empty line.
	return slices.DeleteFunc(trimmed, func(line string) bool { return line == "" })
}

func (s *apiSession) contactSave(ctx context.Context, id string, properties []contactProperty) envelope {
	keys, code := s.keyrings(ctx)
	if code != "" {
		return s.fail(code)
	}
	isUID := func(property contactProperty) bool { return property.name == "UID" }
	// An empty UID is no UID.
	properties = slices.DeleteFunc(properties, func(property contactProperty) bool {
		return isUID(property) && strings.TrimSpace(property.value) == ""
	})
	var existing []contactProperty
	if id != "" {
		contact, err := s.client.GetContact(ctx, id)
		if err != nil {
			if !s.wasDeauthed() && contactNotFound(err) {
				return s.fail("contact_not_found")
			}
			return s.failErr(err)
		}
		// What cannot be read cannot have been meant to be replaced.
		row, ok := contactRowOf(keys.userKR, contact.Cards)
		if !ok {
			return s.fail("contact_unreadable")
		}
		existing = rowProperties(row)
	}
	if !slices.ContainsFunc(properties, isUID) {
		if i := slices.IndexFunc(existing, isUID); i >= 0 {
			properties = append(properties, existing[i])
		} else {
			uid := newUID()
			properties = append(properties, contactProperty{lines: []string{"UID:" + uid}, name: "UID", value: uid})
		}
	}
	cards, err := contactCards(keys.userKR, properties)
	if err != nil {
		return s.fail("request_failed")
	}
	if id != "" {
		if _, err := s.client.UpdateContact(ctx, id, proton.UpdateContactReq{Cards: cards}); err != nil {
			return s.failErr(err)
		}
	} else {
		created, err := s.client.CreateContacts(ctx, proton.CreateContactsReq{
			Contacts:  []proton.ContactCards{{Cards: cards}},
			Overwrite: 0,
			Labels:    0,
		})
		if err != nil {
			return s.failErr(err)
		}
		if len(created) != 1 || created[0].Response.Code != proton.SuccessCode || !validID(created[0].Response.Contact.ID) {
			return s.fail("request_failed")
		}
		id = created[0].Response.Contact.ID
	}
	row, ok := contactRowOf(keys.userKR, cards)
	if !ok {
		return s.fail("helper_failed")
	}
	row["id"] = id
	return s.ok(map[string]any{"id": id, "contact": row})
}

// rowProperties returns the properties of a contact row, those of the signed
// cards first.
func rowProperties(row map[string]any) []contactProperty {
	var properties []contactProperty
	for _, key := range []string{"vcard", "unverified_vcard"} {
		text, _ := row[key].(string)
		lines, _ := cardProperties(text)
		for _, line := range lines {
			if (line[0] == ' ' || line[0] == '\t') && len(properties) > 0 {
				last := &properties[len(properties)-1]
				last.lines = append(last.lines, line)
				last.value += line[1:]
				continue
			}
			name, value, _ := splitProperty(line)
			properties = append(properties, contactProperty{lines: []string{line}, name: name, value: value})
		}
	}
	return slices.DeleteFunc(properties, func(property contactProperty) bool {
		return property.name == "UID" && strings.TrimSpace(property.value) == ""
	})
}

// newUID is a random (version 4) UUID as a URN.
func newUID() string {
	var b [16]byte
	// crypto/rand.Read never fails.
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func contactDeleteOp(ctx context.Context, raw []byte) envelope {
	var params contactDeleteParams
	if !decodeStrict(raw, &params) {
		return failure("invalid_request")
	}
	if code := checkBatch(params.IDs); code != "" {
		return failure(code)
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	session := resume(*params.Session)
	defer session.close()
	return session.contactDelete(ctx, params.IDs)
}

// contactDelete deletes contacts and reports per-id outcomes, as delete
// does. go-proton-api's DeleteContacts drops the server's answer for each
// id, so a response hook reads it.
func (s *apiSession) contactDelete(ctx context.Context, ids []string) envelope {
	rows := make([]map[string]any, len(ids))
	if len(ids) == 0 {
		return s.ok(map[string]any{"outcomes": rows})
	}
	codes := map[string]proton.Code{}
	s.client.AddPostRequestHook(func(_ *resty.Client, r *resty.Response) error {
		deleteCodes(r, codes)
		return nil
	})
	if err := s.client.DeleteContacts(ctx, proton.DeleteContactsReq{IDs: ids}); err != nil {
		return s.failErr(err)
	}
	for i, id := range ids {
		switch codes[id] {
		case 0:
			// Nothing says whether this one is gone.
			return s.fail("request_failed")
		case proton.SuccessCode:
			rows[i] = map[string]any{"id": id, "code": nil}
		default:
			rows[i] = map[string]any{"id": id, "code": "request_failed"}
		}
	}
	return s.ok(map[string]any{"outcomes": rows})
}

// deleteCodes adds to codes the server's answer for each id in a successful
// response to PUT /contacts/v4/delete. It adds nothing for any other
// response, or for one it cannot read.
func deleteCodes(r *resty.Response, codes map[string]proton.Code) {
	if r.Request.Method != http.MethodPut || !r.IsSuccess() {
		return
	}
	target, err := url.Parse(r.Request.URL)
	if err != nil || !strings.HasSuffix(target.Path, "/contacts/v4/delete") {
		return
	}
	var body struct {
		Responses []struct {
			ID       string
			Response struct{ Code proton.Code }
		}
	}
	if err := json.Unmarshal(r.Body(), &body); err != nil {
		return
	}
	for _, response := range body.Responses {
		codes[response.ID] = response.Response.Code
	}
}
