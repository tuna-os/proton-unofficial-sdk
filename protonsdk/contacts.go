package protonsdk

import (
	"context"
	"strings"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-vcard"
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
// parser panic included: one broken contact must not fail the page.
func contactRowOf(userKR *crypto.KeyRing, cards proton.Cards) (row map[string]any, ok bool) {
	defer func() {
		if recover() != nil {
			row, ok = nil, false
		}
	}()
	var signed, unsigned proton.Cards
	for _, card := range cards {
		if card.Type&proton.CardTypeSigned != 0 {
			signed = append(signed, card)
		} else {
			unsigned = append(unsigned, card)
		}
	}
	row = map[string]any{}
	for key, part := range map[string]proton.Cards{"vcard": signed, "unverified_vcard": unsigned} {
		if len(part) == 0 {
			row[key] = nil
			continue
		}
		merged, err := part.Merge(userKR)
		if err != nil {
			return nil, false
		}
		var text strings.Builder
		if err := vcard.NewEncoder(&text).Encode(merged); err != nil {
			return nil, false
		}
		row[key] = text.String()
	}
	return row, true
}
