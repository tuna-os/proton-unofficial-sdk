package protonsdk

import (
	"context"
	"strings"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// Every contact on a page is one request of its own (the listing carries no
// cards), so a page is kept small enough for the operation budget.
const maxContactPage = 50

const maxContactPageNumber = 1_000_000

type contactsSyncParams struct {
	envelopeFields
	sessionRequest
	Limit *int `json:"limit"`
	Page  *int `json:"page"`
}

func contactsSyncOp(ctx context.Context, raw []byte) envelope {
	var params contactsSyncParams
	if !decodeStrict(raw, &params) || params.Limit == nil {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	page := 0
	if params.Page != nil {
		page = *params.Page
	}
	limit := *params.Limit
	if limit <= 0 || limit > maxContactPage || page < 0 || page > maxContactPageNumber {
		return failure("invalid_page")
	}
	session := resume(*params.Session)
	defer session.close()
	return session.contactsSync(ctx, limit, page)
}

// contactsSync returns one page of the address book, each contact's cards
// decrypted and their signatures checked with the user keys. A contact with
// a card that does neither is named in unreadable and none of its data is
// returned.
func (s *apiSession) contactsSync(ctx context.Context, limit, page int) envelope {
	total, err := s.client.CountContacts(ctx)
	if err != nil {
		return s.failErr(err)
	}
	contacts := []map[string]any{}
	unreadable := []string{}
	var listed []proton.Contact
	// A page past the end is not asked for.
	if int64(page)*int64(limit) < int64(total) {
		if listed, err = s.client.GetContacts(ctx, page, limit); err != nil {
			return s.failErr(err)
		}
	}
	if len(listed) > 0 {
		keys, code := s.keyrings(ctx)
		if code != "" {
			return s.fail(code)
		}
		for _, entry := range listed {
			if !validID(entry.ID) {
				continue
			}
			contact, err := s.client.GetContact(ctx, entry.ID)
			if err != nil {
				return s.failErr(err)
			}
			row, ok := contactRowOf(keys.userKR, contact.Cards)
			if !ok {
				unreadable = append(unreadable, entry.ID)
				continue
			}
			row["id"] = entry.ID
			contacts = append(contacts, row)
		}
	}
	result := map[string]any{"contacts": contacts, "unreadable": unreadable, "total": total, "next_page": nil}
	if int64(page+1)*int64(limit) < int64(total) {
		result["next_page"] = page + 1
	}
	return s.ok(result)
}

// contactRowOf merges a contact's signed cards into vcard and the others
// into unverified_vcard, so that what nobody signed cannot pass for what the
// account did. It reports false when any card fails to open or verify, a
// panic included: one broken contact must not fail the page.
func contactRowOf(userKR *crypto.KeyRing, cards proton.Cards) (row map[string]any, ok bool) {
	defer func() {
		if recover() != nil {
			row, ok = nil, false
		}
	}()
	// A list stays nil, and its vCard null, until a card belongs to it.
	var signed, unsigned []string
	for _, card := range cards {
		text, err := openCard(userKR, card)
		if err != nil {
			return nil, false
		}
		properties, ok := cardProperties(text)
		if !ok {
			return nil, false
		}
		list := &unsigned
		if card.Type&proton.CardTypeSigned != 0 {
			list = &signed
		}
		if *list == nil {
			*list = []string{"BEGIN:VCARD", "VERSION:4.0"}
		}
		*list = append(*list, properties...)
	}
	return map[string]any{"vcard": closeVCard(signed), "unverified_vcard": closeVCard(unsigned)}, true
}

func closeVCard(lines []string) any {
	if lines == nil {
		return nil
	}
	return strings.Join(append(lines, "END:VCARD"), "\r\n") + "\r\n"
}

// openCard returns a card's text, decrypted and with its signature checked as
// its type says. go-proton-api does the same, but returns only what its vCard
// parser keeps, and that parser drops quotes, escapes and whole lines.
func openCard(userKR *crypto.KeyRing, card *proton.Card) (string, error) {
	text := card.Data
	if card.Type&proton.CardTypeEncrypted != 0 {
		message, err := crypto.NewPGPMessageFromArmored(text)
		if err != nil {
			return "", err
		}
		plain, err := userKR.Decrypt(message, nil, crypto.GetUnixTime())
		if err != nil {
			return "", err
		}
		text = plain.GetString()
	}
	if card.Type&proton.CardTypeSigned == 0 {
		return text, nil
	}
	signature, err := crypto.NewPGPSignatureFromArmored(card.Signature)
	if err != nil {
		return "", err
	}
	verify := func(signed string) error {
		return userKR.VerifyDetached(crypto.NewPlainMessageFromString(signed), signature, crypto.GetUnixTime())
	}
	err = verify(text)
	// Proton's web client signs a card that is only signed without the
	// spaces and tabs that end its lines, but stores it with them.
	if err != nil && card.Type&proton.CardTypeEncrypted == 0 {
		err = verify(trimLineEnds(text))
	}
	return text, err
}

func trimLineEnds(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t\r")
	}
	return strings.Join(lines, "\n")
}

// cardProperties returns the lines of a card's properties as they stand,
// folds included, without BEGIN, VERSION and END.
func cardProperties(text string) ([]string, bool) {
	// Unfold, keeping each property's own lines.
	var properties [][]string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
		case (line[0] == ' ' || line[0] == '\t') && len(properties) > 0:
			last := len(properties) - 1
			properties[last] = append(properties[last], line)
		default:
			properties = append(properties, []string{line})
		}
	}
	if len(properties) < 2 || !isLine(properties[0], "BEGIN:VCARD") || !isLine(properties[len(properties)-1], "END:VCARD") {
		return nil, false
	}
	lines := []string{}
	for _, property := range properties[1 : len(properties)-1] {
		name := property[0]
		if end := strings.IndexAny(name, ";:"); end >= 0 {
			name = name[:end]
		}
		switch {
		case strings.EqualFold(name, "BEGIN"), strings.EqualFold(name, "END"):
			return nil, false
		case strings.EqualFold(name, "VERSION"):
		default:
			lines = append(lines, property...)
		}
	}
	return lines, true
}

// isLine reports whether a property is the one line want, give or take case
// and trailing spaces.
func isLine(property []string, want string) bool {
	return len(property) == 1 && strings.EqualFold(strings.TrimRight(property[0], " \t"), want)
}
