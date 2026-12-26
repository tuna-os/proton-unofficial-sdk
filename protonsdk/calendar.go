package protonsdk

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

const (
	calendarsPath    = "/calendar/v1"
	calendarBootPath = "/calendar/v2"
	eventPageSize    = 100
	// One reply holds the events of at most this many series and single
	// events, plus whatever completes the series.
	maxEventsPerReply = 100
	// A range wider than this is refused: a caller shows months, and lists
	// further ones when they are looked at.
	maxEventRange = 400 * 24 * time.Hour
	// The API takes seconds since 1970; this is the year 9999.
	maxEventTime = int64(253_402_300_799)
	// How many authors of one reply's events have their keys looked up.
	maxAuthorLookups = 20
	// Pages of attendee answers read for one event beyond the first.
	maxAttendeePages = 10
	// Changed occurrences of one series.
	maxSeriesPages = 10
	// Proton's clients' MAX_CHARS_API.UID, with room to spare.
	maxUIDBytes = 1000
)

// The API answers a range in four parts (web client,
// CalendarEventsQueryType): events with a time and all-day events, each
// split into those that start in the range and those that started before it
// and reach into it, or repeat into it.
const eventQueryTypes = 4

type calendarsParams struct {
	envelopeFields
	sessionRequest
}

type calendarEventsParams struct {
	envelopeFields
	sessionRequest
	Calendar *string `json:"calendar"`
	StartMS  *int64  `json:"start_ms"`
	EndMS    *int64  `json:"end_ms"`
	Cursor   *string `json:"cursor"`
	Since    *string `json:"since"`
}

type rawCalendar struct {
	ID      string
	Type    int
	Owner   struct{ Email string }
	Members []rawMember
}

type rawMember struct {
	ID          string
	Email       string
	AddressID   string
	Name        string
	Description string
	Color       string
	Display     *int
	Flags       *int
	Permissions int
}

var calendarKinds = map[int]string{0: "personal", 1: "subscription", 2: "holidays"}

const (
	calendarWrite  = 1 << 4 // the web client's CALENDAR_PERMISSIONS.WRITE
	calendarActive = 1      // and CALENDAR_FLAGS.ACTIVE
)

func calendarsOp(ctx context.Context, raw []byte) envelope {
	var params calendarsParams
	if !decodeStrict(raw, &params) {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	session := resumeFor(ctx, *params.Session)
	defer session.close()
	return session.calendars(ctx)
}

func (s *apiSession) calendars(ctx context.Context) envelope {
	addresses, err := s.client.GetAddresses(ctx)
	if err != nil {
		return s.failErr(err)
	}
	var reply struct{ Calendars []rawCalendar }
	if err := s.get(ctx, calendarsPath, url.Values{"ReturnFlags": {"1"}}, &reply); err != nil {
		return s.failErr(err)
	}
	rows := []map[string]any{}
	for _, calendar := range reply.Calendars {
		if !validID(calendar.ID) {
			continue
		}
		kind, ok := calendarKinds[calendar.Type]
		if !ok {
			kind = "other"
		}
		member, _ := ownMember(calendar.Members, addresses)
		rows = append(rows, map[string]any{
			"id": calendar.ID, "name": member.Name, "description": member.Description, "color": member.Color,
			"kind": kind, "owner": calendar.Owner.Email, "address": member.Email,
			"can_write":    kind == "personal" && member.Permissions&calendarWrite != 0,
			"is_hidden":    member.Display != nil && *member.Display == 0,
			"is_available": member.Flags == nil || *member.Flags&calendarActive != 0,
		})
	}
	return s.ok(map[string]any{"calendars": rows})
}

// ownMember is the account's membership of a calendar and the address it is
// a member with.
func ownMember(members []rawMember, addresses []proton.Address) (rawMember, proton.Address) {
	for _, member := range members {
		for _, address := range addresses {
			if member.AddressID != "" && member.AddressID == address.ID ||
				canonicalAddress(member.Email) == canonicalAddress(address.Email) && member.Email != "" {
				return member, address
			}
		}
	}
	return rawMember{}, proton.Address{}
}

// eventCursor is where a range listing goes on.
type eventCursor struct{ kind, page int }

func (c eventCursor) String() string { return strconv.Itoa(c.kind) + "-" + strconv.Itoa(c.page) }

func parseEventCursor(text string) (eventCursor, bool) {
	kind, page, ok := strings.Cut(text, "-")
	if !ok {
		return eventCursor{}, false
	}
	var cursor eventCursor
	var errKind, errPage error
	cursor.kind, errKind = strconv.Atoi(kind)
	cursor.page, errPage = strconv.Atoi(page)
	ok = errKind == nil && errPage == nil && cursor.kind >= 0 && cursor.kind < eventQueryTypes &&
		cursor.page >= 0 && cursor.page <= 1_000_000 && cursor.String() == text
	return cursor, ok
}

func calendarEventsOp(ctx context.Context, raw []byte) envelope {
	var params calendarEventsParams
	if !decodeStrict(raw, &params) || params.Calendar == nil {
		return failure("invalid_request")
	}
	// Either a range or the changes since an event id.
	if isRange := params.StartMS != nil && params.EndMS != nil; isRange == (params.Since != nil) ||
		params.Since != nil && (params.StartMS != nil || params.EndMS != nil || params.Cursor != nil) {
		return failure("invalid_request")
	}
	if !params.Session.usable() {
		return failure("session_invalid")
	}
	for _, id := range []*string{params.Calendar, params.Since} {
		if id != nil && !validID(*id) {
			return failure("invalid_id")
		}
	}
	var from eventCursor
	var start, end int64
	if params.Since == nil {
		start, end = *params.StartMS/1000, *params.EndMS/1000
		if start < 0 || *params.StartMS < 0 || end <= start || end > maxEventTime || end-start > int64(maxEventRange/time.Second) {
			return failure("invalid_range")
		}
		if params.Cursor != nil {
			var ok bool
			if from, ok = parseEventCursor(*params.Cursor); !ok {
				return failure("invalid_page")
			}
		}
	}
	session := resumeFor(ctx, *params.Session)
	defer session.close()
	if params.Since != nil {
		return session.calendarChanges(ctx, *params.Calendar, *params.Since)
	}
	return session.calendarRange(ctx, *params.Calendar, start, end, from, params.Cursor == nil)
}

// calendarReader opens the events of one calendar.
type calendarReader struct {
	session  *apiSession
	id       string
	calKR    *crypto.KeyRing
	keys     unlocked
	partDay  []rawNotification
	fullDay  []rawNotification
	authors  map[string]*crypto.KeyRing
	ownRings map[string]*crypto.KeyRing
}

// openCalendar unlocks a calendar: the member's passphrase opens with the
// key of the address the account is a member with, and the calendar's keys
// open with the passphrase.
func (s *apiSession) openCalendar(ctx context.Context, id string) (*calendarReader, string) {
	keys, code := s.keyrings(ctx)
	if code != "" {
		return nil, code
	}
	var boot struct {
		Keys             proton.CalendarKeys
		Passphrase       proton.CalendarPassphrase
		Members          []rawMember
		CalendarSettings struct {
			DefaultPartDayNotifications []rawNotification
			DefaultFullDayNotifications []rawNotification
		}
	}
	if err := s.get(ctx, calendarBootPath+"/"+id+"/bootstrap", nil, &boot); err != nil {
		if !s.wasDeauthed() && notFound(err) {
			return nil, "calendar_not_found"
		}
		return nil, s.classify(err)
	}
	reader := &calendarReader{
		session: s, id: id, keys: keys,
		partDay:  boot.CalendarSettings.DefaultPartDayNotifications,
		fullDay:  boot.CalendarSettings.DefaultFullDayNotifications,
		authors:  map[string]*crypto.KeyRing{},
		ownRings: map[string]*crypto.KeyRing{},
	}
	for _, address := range keys.addresses {
		if ring := keys.addrKRs[address.ID]; ring != nil {
			reader.ownRings[canonicalAddress(address.Email)] = ring
		}
	}
	member, address := ownMember(boot.Members, keys.addresses)
	ring := keys.addrKRs[address.ID]
	if ring == nil {
		return nil, "calendar_unavailable"
	}
	for _, sealed := range boot.Passphrase.MemberPassphrases {
		if sealed.MemberID != member.ID {
			continue
		}
		// Who signed the passphrase does not matter for reading: in a shared
		// calendar it is the person who shared it, and what the events are
		// worth is decided by the events' own signatures.
		passphrase, err := decryptText(ring, sealed.Passphrase)
		if err != nil {
			continue
		}
		if calKR, err := boot.Keys.Unlock([]byte(passphrase)); err == nil && calKR.CountDecryptionEntities() > 0 {
			reader.calKR = calKR
			return reader, ""
		}
	}
	return nil, "calendar_unavailable"
}

// authorRing finds the keys of an event's author: the account's own, or what
// the key server has for the address, without keys marked as compromised.
func (r *calendarReader) authorRing(ctx context.Context) authorKeys {
	return func(author string) (*crypto.KeyRing, bool) {
		author = canonicalAddress(author)
		if ring := r.ownRings[author]; ring != nil {
			return ring, true
		}
		if ring, known := r.authors[author]; known {
			return ring, false
		}
		if len(r.authors) >= maxAuthorLookups || !validAddress(author) {
			return nil, false
		}
		r.authors[author] = nil
		found, _, err := r.session.client.GetPublicKeys(ctx, author)
		if err != nil {
			return nil, false
		}
		ring, err := crypto.NewKeyRing(nil)
		if err != nil {
			return nil, false
		}
		for _, candidate := range found {
			if candidate.Flags&proton.KeyStateTrusted == 0 {
				continue
			}
			if key, err := crypto.NewKeyFromArmored(candidate.PublicKey); err == nil {
				_ = ring.AddKey(key)
			}
		}
		if ring.CountEntities() > 0 {
			r.authors[author] = ring
		}
		return r.authors[author], false
	}
}

func (r *calendarReader) row(ctx context.Context, event *rawEvent) (map[string]any, error) {
	for page := 1; event.AttendeesInfo.MoreAttendees != 0 && page <= maxAttendeePages; page++ {
		var more struct {
			Attendees     []rawAttendee
			MoreAttendees int
		}
		path := calendarsPath + "/" + r.id + "/events/" + event.ID + "/attendees"
		if err := r.session.get(ctx, path, url.Values{"Page": {strconv.Itoa(page)}}, &more); err != nil {
			return nil, err
		}
		event.AttendeesInfo.Attendees = append(event.AttendeesInfo.Attendees, more.Attendees...)
		event.AttendeesInfo.MoreAttendees = more.MoreAttendees
	}
	defaults := r.partDay
	if event.FullDay != 0 {
		defaults = r.fullDay
	}
	opened := openCalendarEvent(event, r.calKR, r.keys.addrKRs, r.authorRing(ctx), defaults)
	row := map[string]any{
		"id": event.ID, "uid": event.UID, "recurrence_ms": nil, "ical": nil,
		"signature": opened.signature, "signed_by": opened.signedBy, "unsigned_fields": opened.unsigned,
		"code": nil, "color": nil, "modified_ms": max(event.ModifyTime, event.LastEditTime) * 1000,
	}
	if event.RecurrenceID != nil {
		row["recurrence_ms"] = *event.RecurrenceID * 1000
	}
	if opened.hasContent {
		row["ical"] = opened.ical
	}
	if opened.code != "" {
		row["code"] = opened.code
	}
	if event.Color != nil && *event.Color != "" {
		row["color"] = *event.Color
	}
	return row, nil
}

type eventPage struct {
	Events []rawEvent
	More   int
}

// events lists a calendar's events by query.
func (r *calendarReader) events(ctx context.Context, page int, query url.Values) (eventPage, error) {
	query.Set("Page", strconv.Itoa(page))
	query.Set("PageSize", strconv.Itoa(eventPageSize))
	var reply eventPage
	err := r.session.get(ctx, calendarsPath+"/"+r.id+"/events", query, &reply)
	return reply, err
}

// series is every event with uid: the repeating event and each changed
// occurrence, wherever in time it was moved to.
func (r *calendarReader) series(ctx context.Context, uid string) ([]rawEvent, error) {
	var all []rawEvent
	for page := range maxSeriesPages {
		reply, err := r.events(ctx, page, url.Values{"UID": {uid}})
		if err != nil {
			return nil, err
		}
		all = append(all, reply.Events...)
		if len(reply.Events) < eventPageSize {
			return all, nil
		}
	}
	return all, nil
}

// calendarRange is the events that touch a range. A series always comes
// whole: the range query leaves out a changed occurrence that was moved out
// of the range, and without it a caller would still show the occurrence it
// replaces.
func (s *apiSession) calendarRange(ctx context.Context, id string, start, end int64, from eventCursor, isFirst bool) envelope {
	result := map[string]any{"calendar": id, "changes": nil, "event_id": nil, "next_cursor": nil}
	reader, code := s.openCalendar(ctx, id)
	if code != "" {
		return s.fail(code)
	}
	if isFirst {
		// Taken before anything is listed, as sync does.
		eventID, err := s.latestCalendarEvent(ctx, id)
		if err != nil {
			return s.failErr(err)
		}
		result["event_id"] = eventID
	}
	rows := []map[string]any{}
	seen := map[string]bool{}
	size := 0
	add := func(event *rawEvent) error {
		if !validID(event.ID) || seen[event.ID] {
			return nil
		}
		seen[event.ID] = true
		row, err := reader.row(ctx, event)
		if err != nil {
			return err
		}
		if ical, ok := row["ical"].(string); ok {
			size += len(ical)
		}
		rows = append(rows, row)
		return nil
	}
	taken := 0
	whole := map[string]bool{}
	at := from
	for at.kind < eventQueryTypes && taken < maxEventsPerReply && size < maxReplyBytes && !isShortOfTime(ctx, changesReserve) {
		page, err := reader.events(ctx, at.page, url.Values{
			"Start": {strconv.FormatInt(start, 10)}, "End": {strconv.FormatInt(end, 10)},
			"Timezone": {"UTC"}, "Type": {strconv.Itoa(at.kind)},
		})
		if err != nil {
			return s.failErr(err)
		}
		for i := range page.Events {
			event := &page.Events[i]
			if event.isRepeating() && event.UID != "" && len(event.UID) <= maxUIDBytes {
				if whole[event.UID] {
					continue
				}
				whole[event.UID] = true
				series, err := reader.series(ctx, event.UID)
				if err != nil {
					return s.failErr(err)
				}
				for j := range series {
					if err := add(&series[j]); err != nil {
						return s.failErr(err)
					}
				}
			}
			if err := add(event); err != nil {
				return s.failErr(err)
			}
		}
		taken += len(page.Events)
		if page.More != 0 {
			at.page++
		} else {
			at = eventCursor{kind: at.kind + 1}
		}
	}
	result["events"] = rows
	if at.kind < eventQueryTypes {
		result["next_cursor"] = at.String()
	}
	return s.ok(result)
}

func (s *apiSession) latestCalendarEvent(ctx context.Context, id string) (string, error) {
	var latest struct{ CalendarModelEventID string }
	if err := s.get(ctx, calendarsPath+"/"+id+"/modelevents/latest", nil, &latest); err != nil {
		return "", err
	}
	if !validID(latest.CalendarModelEventID) {
		return "", errUnexpectedReply
	}
	return latest.CalendarModelEventID, nil
}

// calendarChanges replays a calendar's own change log from since.
func (s *apiSession) calendarChanges(ctx context.Context, id, since string) envelope {
	reply := func(eventID string, changes map[string]any) envelope {
		return s.ok(map[string]any{
			"calendar": id, "events": []map[string]any{}, "next_cursor": nil, "event_id": eventID, "changes": changes,
		})
	}
	walked, err := s.walkChanges(ctx, since, func(ctx context.Context, since string) (logStep, error) {
		var event struct {
			CalendarModelEventID string
			Refresh, More        int
			CalendarEvents       []logItem
		}
		if err := s.get(ctx, calendarsPath+"/"+id+"/modelevents/"+since, nil, &event); err != nil {
			return logStep{}, err
		}
		return logStep{
			eventID: event.CalendarModelEventID, items: event.CalendarEvents,
			refresh: event.Refresh != 0, more: event.More != 0,
		}, nil
	}, func(ctx context.Context) (string, error) { return s.latestCalendarEvent(ctx, id) })
	if err != nil {
		if !s.wasDeauthed() && notFound(err) {
			return s.fail("calendar_not_found")
		}
		return s.failErr(err)
	}
	if walked.refresh {
		return reply(walked.eventID, refreshChanges())
	}
	deleted, changed := walked.log.split()
	updated := []map[string]any{}
	if len(changed) > 0 {
		reader, code := s.openCalendar(ctx, id)
		if code != "" {
			return s.fail(code)
		}
		for _, eventID := range changed {
			var found struct{ Event rawEvent }
			if err := s.get(ctx, calendarsPath+"/"+id+"/events/"+eventID, nil, &found); err != nil {
				if s.wasDeauthed() || !notFound(err) {
					return s.failErr(err)
				}
				// Changed, then gone before it could be read.
				deleted = append(deleted, eventID)
				continue
			}
			found.Event.ID = eventID
			row, err := reader.row(ctx, &found.Event)
			if err != nil {
				return s.failErr(err)
			}
			updated = append(updated, row)
		}
	}
	return reply(walked.eventID, map[string]any{
		"refresh": false, "more": walked.more, "deleted": orEmpty(deleted), "updated": updated,
	})
}
