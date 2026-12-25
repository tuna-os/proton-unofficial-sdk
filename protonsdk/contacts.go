package protonsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/go-resty/resty/v2"
)

// Every contact on a page is one request of its own (the listing carries no
// cards), so a page is kept small enough for the operation budget.
const maxContactPage = 50

const maxContactPageNumber = 1_000_000

type contactsSyncParams struct {
	envelopeFields
	sessionRequest
	Limit *int     `json:"limit"`
	Page  *int     `json:"page"`
	Since *string  `json:"since"`
	IDs   []string `json:"ids"`
}

// contactsSyncOp has three modes, told apart by the one field each takes:
// limit (with page) lists the address book, since names what changed, ids
// reads those contacts.
func contactsSyncOp(ctx context.Context, raw []byte) envelope {
	var params contactsSyncParams
	if !decodeStrict(raw, &params) {
		return failure("invalid_request")
	}
	modes := 0
	for _, given := range []bool{params.Limit != nil, params.Since != nil, params.IDs != nil} {
		if given {
			modes++
		}
	}
	if modes != 1 || (params.Page != nil && params.Limit == nil) {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	var run func(*apiSession) envelope
	switch {
	case params.Since != nil:
		if !validID(*params.Since) {
			return failure("invalid_id")
		}
		run = func(s *apiSession) envelope { return s.contactChanges(ctx, *params.Since) }
	case params.IDs != nil:
		if len(params.IDs) == 0 || len(params.IDs) > maxContactPage {
			return failure("invalid_request")
		}
		for _, id := range params.IDs {
			if !validID(id) {
				return failure("invalid_id")
			}
		}
		run = func(s *apiSession) envelope { return s.contactsByID(ctx, params.IDs) }
	default:
		page := 0
		if params.Page != nil {
			page = *params.Page
		}
		limit := *params.Limit
		if limit <= 0 || limit > maxContactPage || page < 0 || page > maxContactPageNumber {
			return failure("invalid_page")
		}
		run = func(s *apiSession) envelope { return s.contactsSync(ctx, limit, page) }
	}
	session := resume(*params.Session)
	defer session.close()
	return run(session)
}

// contactsSync returns one page of the address book. Page 0 also names the
// event id to ask for changes from, taken before the listing so that what
// changes during the walk is not lost.
func (s *apiSession) contactsSync(ctx context.Context, limit, page int) envelope {
	eventID := ""
	if page == 0 {
		var err error
		if eventID, err = s.client.GetLatestEventID(ctx); err != nil {
			return s.failErr(err)
		}
	}
	total, err := s.client.CountContacts(ctx)
	if err != nil {
		return s.failErr(err)
	}
	reader := contactReader{session: s, contacts: []map[string]any{}, unreadable: []string{}}
	var listed []proton.Contact
	// A page past the end is not asked for.
	if int64(page)*int64(limit) < int64(total) {
		if listed, err = s.client.GetContacts(ctx, page, limit); err != nil {
			return s.failErr(err)
		}
	}
	for _, entry := range listed {
		if !validID(entry.ID) {
			continue
		}
		contact, err := s.client.GetContact(ctx, entry.ID)
		if err != nil {
			return s.failErr(err)
		}
		if code := reader.add(ctx, entry.ID, contact.Cards); code != "" {
			return s.fail(code)
		}
	}
	result := map[string]any{"contacts": reader.contacts, "unreadable": reader.unreadable, "total": total, "next_page": nil}
	if page == 0 {
		result["event_id"] = eventID
	}
	if int64(page+1)*int64(limit) < int64(total) {
		result["next_page"] = page + 1
	}
	return s.ok(result)
}

// contactsByID reads the named contacts. One the server says it does not
// have is named in deleted; any other failure fails the call, so that it
// cannot pass for a deletion.
func (s *apiSession) contactsByID(ctx context.Context, ids []string) envelope {
	reader := contactReader{session: s, contacts: []map[string]any{}, unreadable: []string{}}
	deleted := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		contact, err := s.client.GetContact(ctx, id)
		switch {
		case err != nil && !s.wasDeauthed() && contactNotFound(err):
			deleted = append(deleted, id)
		case err != nil:
			return s.failErr(err)
		default:
			if code := reader.add(ctx, id, contact.Cards); code != "" {
				return s.fail(code)
			}
		}
	}
	return s.ok(map[string]any{"contacts": reader.contacts, "unreadable": reader.unreadable, "deleted": deleted})
}

// Proton's API code for an object that does not exist.
const codeNotExists proton.Code = 2501

func contactNotFound(err error) bool {
	var apiErr *proton.APIError
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound ||
		(apiErr.Status == http.StatusUnprocessableEntity && apiErr.Code == codeNotExists))
}

// contactReader collects contact rows, unlocking the keys for the first one.
type contactReader struct {
	session    *apiSession
	userKR     *crypto.KeyRing
	contacts   []map[string]any
	unreadable []string
}

// add decrypts and verifies one contact's cards with the user keys. A contact
// with a card that does neither is named in unreadable and none of its data
// is returned. It returns the code to fail with, if the keys do not open.
func (r *contactReader) add(ctx context.Context, id string, cards proton.Cards) string {
	if r.userKR == nil {
		keys, code := r.session.keyrings(ctx)
		if code != "" {
			return code
		}
		r.userKR = keys.userKR
	}
	row, ok := contactRowOf(r.userKR, cards)
	if !ok {
		r.unreadable = append(r.unreadable, id)
		return ""
	}
	row["id"] = id
	r.contacts = append(r.contacts, row)
	return ""
}

// contactChanges names the contacts created, changed or deleted since an
// event id. It returns ids only: one call must not fetch an unbounded number
// of contacts.
//
// go-proton-api's Event has no contacts field, so a response hook reads it
// from the bodies of the events the client fetches.
func (s *apiSession) contactChanges(ctx context.Context, since string) envelope {
	// The log folds any kind of item; contact events have the same shape.
	var log messageLog
	s.client.AddPostRequestHook(func(_ *resty.Client, r *resty.Response) error {
		items, err := contactEvents(r)
		for _, item := range items {
			log.add(proton.MessageEvent{EventItem: item})
		}
		return err
	})
	refreshAsked := false
	eventID, refresh, more, err := s.walkEvents(ctx, since, func(event proton.Event) {
		refreshAsked = refreshAsked || event.Refresh != 0
	})
	if err != nil {
		return s.failErr(err)
	}
	var deleted, updated []string
	if refresh || refreshAsked {
		refresh, more = true, false
	} else {
		deleted, updated = log.split()
	}
	return s.ok(map[string]any{
		"event_id": eventID, "refresh": refresh, "more": more,
		"updated": orEmpty(updated), "deleted": orEmpty(deleted),
	})
}

var errContactEvents = errors.New("unreadable contact events")

// contactEvents returns the contact changes of a successful response to
// GET /core/v4/events/{id}, and nothing for any other response.
func contactEvents(r *resty.Response) ([]proton.EventItem, error) {
	if r.Request.Method != http.MethodGet || !r.IsSuccess() {
		return nil, nil
	}
	target, err := url.Parse(r.Request.URL)
	if err != nil {
		return nil, errContactEvents
	}
	dir, last := path.Split(target.Path)
	if !strings.HasSuffix(dir, "/core/v4/events/") || last == "latest" {
		return nil, nil
	}
	var body struct {
		Contacts []struct {
			ID     string
			Action *proton.EventAction
		}
	}
	if err := json.Unmarshal(r.Body(), &body); err != nil {
		return nil, errContactEvents
	}
	items := make([]proton.EventItem, 0, len(body.Contacts))
	for _, contact := range body.Contacts {
		// A missing action would read as a deletion.
		if contact.Action == nil {
			return nil, errContactEvents
		}
		items = append(items, proton.EventItem{ID: contact.ID, Action: *contact.Action})
	}
	return items, nil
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
