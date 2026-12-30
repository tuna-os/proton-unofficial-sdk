package protonsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

const (
	contactsPath = "/contacts/v4/contacts"
	// The API's caps: ids per listing page, whole contacts per export page.
	contactIDPage     = 1000
	contactExportPage = 50
	// One reply carries at most this many export pages, and stops early once
	// it holds this much card data.
	maxExportRounds = 4
	maxReplyBytes   = 8 * 1024 * 1024
	// What one reply reads again after a change: contacts or events. More
	// than twice that in one step of the log means listing anew is cheaper.
	maxChangedItems = 100
	// Reading a log stops this close to the deadline and reports more.
	changesReserve = 25 * time.Second
	maxLogSteps    = 500
)

// A listed contact whose id cannot be passed back fails the listing: left
// out, it would look deleted.
var errInvalidID = errors.New("the server listed an id that is not valid")

// Proton's web client's EVENT_ERRORS.CONTACTS; the library names only the
// mail flag.
const refreshContacts = 2

type contactsSyncParams struct {
	envelopeFields
	sessionRequest
	Cursor *string `json:"cursor"`
	Since  *string `json:"since"`
}

type contactSaveParams struct {
	envelopeFields
	sessionRequest
	ID    *string `json:"id"`
	VCard *string `json:"vcard"`
}

type contactDeleteParams struct {
	envelopeFields
	sessionRequest
	IDs []string `json:"ids"`
}

func contactsSyncOp(ctx context.Context, raw []byte) envelope {
	var params contactsSyncParams
	if !decodeStrict(raw, &params) || params.Cursor != nil && params.Since != nil {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	if params.Since != nil && !validID(*params.Since) {
		return failure("invalid_id")
	}
	var from exportCursor
	if params.Cursor != nil {
		var ok bool
		if from, ok = parseExportCursor(*params.Cursor); !ok {
			return failure("invalid_page")
		}
	}
	session := resumeFor(ctx, *params.Session)
	defer session.close()
	if params.Since != nil {
		return session.contactChanges(ctx, *params.Since)
	}
	return session.contactList(ctx, from, params.Cursor == nil)
}

// exportCursor is where a listing goes on: the next export page, and how
// many contacts there were when the previous one was read.
type exportCursor struct{ page, total int }

func (c exportCursor) String() string {
	return strconv.Itoa(c.page) + "-" + strconv.Itoa(c.total)
}

func parseExportCursor(text string) (exportCursor, bool) {
	page, total, ok := strings.Cut(text, "-")
	if !ok {
		return exportCursor{}, false
	}
	var cursor exportCursor
	var errPage, errTotal error
	cursor.page, errPage = strconv.Atoi(page)
	cursor.total, errTotal = strconv.Atoi(total)
	ok = errPage == nil && errTotal == nil && cursor.page > 0 && cursor.page <= 1_000_000 &&
		cursor.total >= 0 && cursor.total <= 100_000_000 && cursor.String() == text
	return cursor, ok
}

// contactList is one part of every contact. The API exports them in
// numbered pages, so a contact deleted while a caller pages moves the later
// ones up and one could fall between two pages: when the total shrank, the
// listing steps back as many pages as that takes, and the caller sees some
// contacts twice rather than one not at all.
func (s *apiSession) contactList(ctx context.Context, from exportCursor, isFirst bool) envelope {
	result := map[string]any{"changes": nil, "event_id": nil, "all_ids": nil}
	if isFirst {
		// Taken before anything is listed, as sync does.
		eventID, err := s.client.GetLatestEventID(ctx)
		if err != nil {
			return s.failErr(err)
		}
		result["event_id"] = eventID
		ids, err := s.contactIDs(ctx)
		if errors.Is(err, errInvalidID) {
			return s.fail("invalid_id")
		}
		if err != nil {
			return s.failErr(err)
		}
		if ids != nil {
			result["all_ids"] = ids
		}
	}
	keys, code := s.keyrings(ctx)
	if code != "" {
		return s.fail(code)
	}
	rows := []map[string]any{}
	at, total, size := from.page, 0, 0
	isDone := false
	for round := 0; round < maxExportRounds && size < maxReplyBytes; round++ {
		var page struct {
			Contacts []proton.Contact
			Total    int
		}
		err := s.get(ctx, contactsPath+"/export", url.Values{
			"Page": {strconv.Itoa(at)}, "PageSize": {strconv.Itoa(contactExportPage)},
		}, &page)
		if err != nil {
			return s.failErr(err)
		}
		if gone := from.total - page.Total; round == 0 && gone > 0 && at > 0 {
			from.total = page.Total
			if back := (gone + contactExportPage - 1) / contactExportPage; back > 0 {
				at = max(0, at-back)
				round--
				continue
			}
		}
		total = page.Total
		for _, contact := range page.Contacts {
			if !validID(contact.ID) {
				return s.fail("invalid_id")
			}
			for _, card := range contact.Cards {
				if card != nil {
					size += len(card.Data)
				}
			}
			rows = append(rows, contactRow(contact, keys.userKR))
		}
		at++
		if len(page.Contacts) < contactExportPage || at*contactExportPage >= total && total > 0 {
			isDone = true
			break
		}
	}
	result["contacts"] = rows
	result["total"] = total
	result["next_cursor"] = nil
	if !isDone {
		result["next_cursor"] = exportCursor{page: at, total: total}.String()
	}
	return s.ok(result)
}

// contactIDs lists the id of every contact, or nil when there are too many
// for that to be cheap.
func (s *apiSession) contactIDs(ctx context.Context) ([]string, error) {
	ids := []string{}
	for page := range maxSnapshot / contactIDPage {
		var reply struct {
			Contacts []struct{ ID string }
			Total    int
		}
		err := s.get(ctx, contactsPath, url.Values{
			"Page": {strconv.Itoa(page)}, "PageSize": {strconv.Itoa(contactIDPage)},
		}, &reply)
		if err != nil {
			return nil, err
		}
		if reply.Total > maxSnapshot {
			return nil, nil
		}
		for _, contact := range reply.Contacts {
			if !validID(contact.ID) {
				return nil, errInvalidID
			}
			ids = append(ids, contact.ID)
		}
		if len(reply.Contacts) < contactIDPage {
			return ids, nil
		}
	}
	return ids, nil
}

// contactChanges replays the event log from since: which contacts were
// deleted, and which were created or changed, read again as they are now.
func (s *apiSession) contactChanges(ctx context.Context, since string) envelope {
	reply := func(eventID string, changes map[string]any) envelope {
		return s.ok(map[string]any{
			"contacts": []map[string]any{}, "total": nil, "next_cursor": nil, "all_ids": nil,
			"event_id": eventID, "changes": changes,
		})
	}
	walked, err := s.walkChanges(ctx, since, s.contactLogStep, func(ctx context.Context) (string, error) {
		return s.client.GetLatestEventID(ctx)
	})
	if err != nil {
		return s.failErr(err)
	}
	if walked.refresh {
		return reply(walked.eventID, refreshChanges())
	}
	deleted, changed := walked.log.split()
	updated := []map[string]any{}
	if len(changed) > 0 {
		keys, code := s.keyrings(ctx)
		if code != "" {
			return s.fail(code)
		}
		for _, id := range changed {
			contact, err := s.client.GetContact(ctx, id)
			if err != nil {
				if s.wasDeauthed() || !notFound(err) {
					return s.failErr(err)
				}
				// Changed, then gone before it could be read.
				deleted = append(deleted, id)
				continue
			}
			contact.ID = id
			updated = append(updated, contactRow(contact, keys.userKR))
		}
	}
	return reply(walked.eventID, map[string]any{
		"refresh": false, "more": walked.more, "deleted": orEmpty(deleted), "updated": updated,
	})
}

// logItem is one entry of a change log; the logs of contacts and of a
// calendar's events agree on this much.
type logItem struct {
	ID     string
	Action proton.EventAction
}

// UnmarshalJSON refuses an item without an action, which would read as a
// deletion.
func (i *logItem) UnmarshalJSON(data []byte) error {
	var item struct {
		ID     string
		Action *proton.EventAction
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	if item.Action == nil {
		return errUnexpectedReply
	}
	i.ID, i.Action = item.ID, *item.Action
	return nil
}

// logStep is one step of a change log.
type logStep struct {
	eventID string
	items   []logItem
	refresh bool
	more    bool
}

// coreEvent is the part of an event the library does not decode.
type coreEvent struct {
	EventID         string
	Refresh         int
	More            int
	Contacts        []logItem
	Calendars       []logItem
	CalendarMembers []logItem
}

func (e coreEvent) contactsChanged() bool {
	return len(e.Contacts) > 0 || e.Refresh&refreshContacts != 0
}

func (e coreEvent) calendarsChanged() bool {
	return len(e.Calendars) > 0 || len(e.CalendarMembers) > 0 || e.Refresh == int(proton.RefreshAll)
}

func (s *apiSession) contactLogStep(ctx context.Context, since string) (logStep, error) {
	var event coreEvent
	if err := s.get(ctx, "/core/v4/events/"+since, nil, &event); err != nil {
		return logStep{}, err
	}
	return logStep{
		eventID: event.EventID,
		items:   event.Contacts,
		refresh: event.Refresh&refreshContacts != 0,
		more:    event.More != 0,
	}, nil
}

type walkedLog struct {
	eventID       string
	log           messageLog
	refresh, more bool
}

// walkChanges reads a change log from since until its end, until enough
// changed for one reply, or until time runs short; more then says that the
// log goes on. refresh means the log cannot tell what changed: the id is
// unknown to the server, the server asks for it, or one step changed more
// than is worth reading item by item.
func (s *apiSession) walkChanges(
	ctx context.Context, since string,
	step func(ctx context.Context, since string) (logStep, error),
	latest func(ctx context.Context) (string, error),
) (walkedLog, error) {
	walked := walkedLog{eventID: since}
	for range maxLogSteps {
		next, err := step(ctx, walked.eventID)
		if err != nil {
			if !staleEvent(err) || s.wasDeauthed() {
				return walkedLog{}, err
			}
			next.refresh = true
		} else if !validID(next.eventID) {
			return walkedLog{}, errUnexpectedReply
		}
		walked.eventID = next.eventID
		for _, item := range next.items {
			walked.log.add(proton.MessageEvent{EventItem: proton.EventItem{ID: item.ID, Action: item.Action}})
		}
		if next.refresh || len(walked.log.order) > 2*maxChangedItems {
			eventID, err := latest(ctx)
			if err != nil {
				return walkedLog{}, err
			}
			return walkedLog{eventID: eventID, refresh: true}, nil
		}
		walked.more = next.more
		if !next.more || len(walked.log.order) >= maxChangedItems || isShortOfTime(ctx, changesReserve) {
			break
		}
	}
	return walked, nil
}

func isShortOfTime(ctx context.Context, reserve time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < reserve
}

func contactRow(contact proton.Contact, userKR *crypto.KeyRing) map[string]any {
	opened := openCards(contact.Cards, userKR)
	return openContactRow(contact.ID, contact.Name, contact.UID, contact.ModifyTime, opened)
}

func openContactRow(id, name, uid string, modified int64, opened openContact) map[string]any {
	if own := opened.first("UID"); own != "" {
		uid = own
	}
	var code any
	if opened.code != "" {
		code = opened.code
	}
	return map[string]any{
		"id": id, "uid": uid, "server_name": name, "vcard": opened.vcard(),
		"unverified_vcard": opened.unverifiedVCard(),
		"signature":        opened.signature, "unsigned_fields": opened.unsigned,
		"code": code, "modified_ms": modified * 1000,
	}
}

func contactSaveOp(ctx context.Context, raw []byte) envelope {
	var params contactSaveParams
	if !decodeStrict(raw, &params) || params.VCard == nil {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	if params.ID != nil && !validID(*params.ID) {
		return failure("invalid_id")
	}
	if len(*params.VCard) > maxContactBytes {
		return failure("contact_too_large")
	}
	sent, version, err := parseVCard(*params.VCard)
	if err != nil {
		return failure("invalid_contact")
	}
	session := resumeFor(ctx, *params.Session)
	defer session.close()
	return session.saveContact(ctx, params.ID, sent, version)
}

func (s *apiSession) saveContact(ctx context.Context, id *string, sent []contentLine, version string) envelope {
	// Refused before any request where no stored contact is needed for it.
	if id == nil {
		if _, err := mergeVCard(sent, nil); err != nil {
			return s.fail("invalid_contact")
		}
	}
	keys, code := s.keyrings(ctx)
	if code != "" {
		return s.fail(code)
	}
	var stored []contentLine
	if id != nil {
		contact, err := s.client.GetContact(ctx, *id)
		if err != nil {
			if !s.wasDeauthed() && notFound(err) {
				return s.fail("contact_not_found")
			}
			return s.failErr(err)
		}
		opened := openCards(contact.Cards, keys.userKR)
		// Saving signs the whole contact. What cannot be read would be lost,
		// and what the account did not sign must not become signed.
		if opened.code != "" {
			return s.fail(opened.code)
		}
		if opened.signature != signatureVerified {
			return s.fail("contact_unverified")
		}
		stored = opened.lines
	}
	lines, err := mergeVCard(sent, stored)
	if err != nil {
		return s.fail("invalid_contact")
	}
	if len(formatVCard(version, lines)) > maxContactBytes {
		return s.fail("contact_too_large")
	}
	cards, err := sealCards(lines, version, keys.userKR)
	if err != nil {
		return s.fail("contact_save_failed")
	}
	var saved proton.Contact
	if id != nil {
		if saved, err = s.client.UpdateContact(ctx, *id, proton.UpdateContactReq{Cards: cards}); err != nil {
			return s.saveFailure(err)
		}
		saved.ID = *id
	} else {
		replies, err := s.client.CreateContacts(ctx, proton.CreateContactsReq{
			Contacts: []proton.ContactCards{{Cards: cards}},
		})
		if err != nil {
			return s.saveFailure(err)
		}
		if len(replies) != 1 || replies[0].Response.Code != proton.SuccessCode || !validID(replies[0].Response.Contact.ID) {
			return s.fail("contact_save_failed")
		}
		saved = replies[0].Response.Contact
	}
	return s.ok(map[string]any{"contact": contactRow(proton.Contact{
		ContactMetadata: saved.ContactMetadata, ContactCards: proton.ContactCards{Cards: cards},
	}, keys.userKR)})
}

func (s *apiSession) saveFailure(err error) envelope {
	code := s.classify(err)
	if code == "request_failed" {
		code = "contact_save_failed"
	}
	return s.fail(code)
}

func contactDeleteOp(ctx context.Context, raw []byte) envelope {
	var params contactDeleteParams
	if !decodeStrict(raw, &params) {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	if code := checkBatch(params.IDs); code != "" {
		return failure(code)
	}
	session := resumeFor(ctx, *params.Session)
	defer session.close()
	return session.batch(ctx, params.IDs, session.deleteContacts)
}

var errRefusedItem = errors.New("the server refused an item of a batch")

// itemReplies is how a batch endpoint answers for each id.
type itemReplies struct {
	Responses []struct {
		ID       string
		Response struct{ Code proton.Code }
	}
}

// deleteContacts deletes ids. The API answers for each id inside a
// successful reply, which the library does not look at. An id the reply does
// not answer for is not known to be deleted.
func (s *apiSession) deleteContacts(ctx context.Context, ids ...string) error {
	ctx, seen := watchResponses(ctx)
	if err := s.client.DeleteContacts(ctx, proton.DeleteContactsReq{IDs: ids}); err != nil {
		return err
	}
	var reply itemReplies
	if json.Unmarshal(seen.last(), &reply) != nil {
		return errUnexpectedReply
	}
	answered := map[string]bool{}
	for _, item := range reply.Responses {
		switch item.Response.Code {
		case proton.SuccessCode:
			answered[item.ID] = true
		case 0:
			return errUnexpectedReply
		default:
			return errRefusedItem
		}
	}
	for _, id := range ids {
		if !answered[id] {
			return errUnexpectedReply
		}
	}
	return nil
}
