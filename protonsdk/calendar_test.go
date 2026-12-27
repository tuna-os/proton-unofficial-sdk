package protonsdk

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// diary answers the calendar requests: one calendar, "cal1", whose keys the
// test holds, with events whose parts are signed and encrypted as Proton's
// clients do it.
type diary struct {
	t       *testing.T
	mu      sync.Mutex
	account account
	calKR   *crypto.KeyRing
	keys    []map[string]any
	// passphrase is what the calendar's key opens with.
	passphrase string
	sealedFor  *crypto.KeyRing
	events     []map[string]any
	// inRange says which query type finds an event.
	inRange  map[string]int
	log      []map[string]any
	queries  []url.Values
	rawFlags int
}

func newDiary(f *fixture, owner account) *diary {
	f.t.Helper()
	const passphrase = "made up calendar passphrase"
	key, err := crypto.GenerateKey("Calendar key", "calendar@example.org", "x25519", 0)
	if err != nil {
		f.t.Fatal(err)
	}
	locked, err := key.Lock([]byte(passphrase))
	if err != nil {
		f.t.Fatal(err)
	}
	armored, err := locked.Armor()
	if err != nil {
		f.t.Fatal(err)
	}
	ring, err := crypto.NewKeyRing(key)
	if err != nil {
		f.t.Fatal(err)
	}
	d := &diary{
		t: f.t, account: owner, calKR: ring, passphrase: passphrase, sealedFor: owner.addrKR,
		keys:     []map[string]any{{"ID": "key1", "PrivateKey": armored, "Flags": 3}},
		inRange:  map[string]int{},
		rawFlags: 1,
	}
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool { return d.serve(w, r) })
	return d
}

func (d *diary) member() map[string]any {
	return map[string]any{
		"ID": "member1", "Email": d.account.address.Email, "AddressID": d.account.address.ID, "Name": "Home",
		"Description": "At home", "Color": "#7272a7", "Display": 1, "Flags": d.rawFlags, "Permissions": 127,
	}
}

func (d *diary) serve(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/calendar/") {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	reply := map[string]any{"Code": 1000}
	const base = "/calendar/v1/cal1"
	switch {
	case path == "/calendar/v1":
		reply["Calendars"] = []map[string]any{
			{"ID": "cal1", "Type": 0, "Owner": map[string]any{"Email": d.account.address.Email}, "Members": []any{d.member()}},
			{"ID": "cal2", "Type": 2, "Owner": map[string]any{"Email": "calendar@example.org"}, "Members": []any{}},
			{"ID": "../x", "Type": 0},
		}
	case path == "/calendar/v2/cal1/bootstrap":
		message, err := d.sealedFor.Encrypt(crypto.NewPlainMessageFromString(d.passphrase), nil)
		if err != nil {
			d.t.Error(err)
		}
		armored, _ := message.GetArmored()
		reply["Keys"] = d.keys
		reply["Passphrase"] = map[string]any{"ID": "p1", "MemberPassphrases": []map[string]any{{"MemberID": "member1", "Passphrase": armored, "Signature": ""}}}
		reply["Members"] = []any{d.member()}
		reply["CalendarSettings"] = map[string]any{
			"DefaultPartDayNotifications": []map[string]any{{"Type": 1, "Trigger": "-PT15M"}, {"Type": 0, "Trigger": "-PT1H"}},
			"DefaultFullDayNotifications": []map[string]any{{"Type": 1, "Trigger": "-PT9H"}},
		}
	case path == base+"/modelevents/latest":
		reply["CalendarModelEventID"] = fmt.Sprintf("mv%d", len(d.log))
	case strings.HasPrefix(path, base+"/modelevents/mv"):
		step, _ := strconv.Atoi(strings.TrimPrefix(path, base+"/modelevents/mv"))
		reply["CalendarModelEventID"] = fmt.Sprintf("mv%d", min(step+1, len(d.log)))
		if step < len(d.log) {
			for key, value := range d.log[step] {
				reply[key] = value
			}
			if step+1 < len(d.log) {
				reply["More"] = 1
			}
		}
	case path == base+"/events":
		query := r.URL.Query()
		d.queries = append(d.queries, query)
		found := []map[string]any{}
		for _, event := range d.events {
			kind, inRange := d.inRange[event["ID"].(string)]
			if uid := query.Get("UID"); uid != "" && event["UID"] == uid || uid == "" && inRange && strconv.Itoa(kind) == query.Get("Type") {
				found = append(found, event)
			}
		}
		page, _ := strconv.Atoi(query.Get("Page"))
		size, _ := strconv.Atoi(query.Get("PageSize"))
		start := min(page*size, len(found))
		end := min(start+size, len(found))
		reply["Events"] = found[start:end]
		if end < len(found) {
			reply["More"] = 1
		}
	case path == base+"/events/crowded/attendees":
		reply["Attendees"] = []map[string]any{{"Token": "tok2", "Status": 2}}
		reply["MoreAttendees"] = 0
	default:
		for _, event := range d.events {
			if path == base+"/events/"+event["ID"].(string) {
				reply["Event"] = event
			}
		}
		if reply["Event"] == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"Code": 2501, "Error": "server text"})
			return true
		}
	}
	writeJSON(w, http.StatusOK, reply)
	return true
}

func vevent(lines ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR"
}

// part is a signed, clear part of an event.
func (d *diary) part(ring *crypto.KeyRing, author string, lines ...string) map[string]any {
	text := vevent(lines...)
	return map[string]any{"Type": 2, "Data": text, "Signature": signedBy(d.t, ring, text), "Author": author}
}

// sealedParts encrypts texts under one key packet for ring, signed by signer.
func (d *diary) sealedParts(ring, signer *crypto.KeyRing, author string, texts ...string) (packet string, parts []map[string]any) {
	d.t.Helper()
	sessionKey, err := crypto.GenerateSessionKey()
	if err != nil {
		d.t.Fatal(err)
	}
	keyPacket, err := ring.EncryptSessionKey(sessionKey)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, text := range texts {
		data, err := sessionKey.Encrypt(crypto.NewPlainMessageFromString(text))
		if err != nil {
			d.t.Fatal(err)
		}
		parts = append(parts, map[string]any{
			"Type": 3, "Data": base64.StdEncoding.EncodeToString(data), "Signature": signedBy(d.t, signer, text), "Author": author,
		})
	}
	return base64.StdEncoding.EncodeToString(keyPacket), parts
}

// add stores an event of the account's own: the times signed, the summary
// encrypted. kind is the range query that finds it, -1 for none.
func (d *diary) add(id, uid string, kind int, summary string, signed ...string) map[string]any {
	email, ring := d.account.address.Email, d.account.addrKR
	packet, parts := d.sealedParts(d.calKR, ring, email, vevent("UID:"+uid, "DTSTAMP:20261201T000000Z", "SUMMARY:"+summary))
	event := map[string]any{
		"ID": id, "UID": uid, "CalendarID": "cal1", "ModifyTime": 1_700_000_000, "FullDay": 0, "RRule": nil, "RecurrenceID": nil,
		"SharedKeyPacket": packet, "CalendarKeyPacket": nil, "AddressKeyPacket": nil, "AddressID": nil, "Color": nil, "Notifications": nil,
		"SharedEvents":   []map[string]any{d.part(ring, email, append([]string{"UID:" + uid, "DTSTAMP:20261201T000000Z"}, signed...)...), parts[0]},
		"CalendarEvents": []any{}, "AttendeesEvents": []any{}, "PersonalEvents": []any{},
		"AttendeesInfo": map[string]any{"Attendees": []any{}, "MoreAttendees": 0},
	}
	d.events = append(d.events, event)
	if kind >= 0 {
		d.inRange[id] = kind
	}
	return event
}

const (
	december = int64(1_796_083_200_000) // 2026-12-01
	january  = int64(1_798_761_600_000) // 2027-01-01
)

func listEvents(t *testing.T, session map[string]any, extra map[string]any) map[string]any {
	t.Helper()
	request := map[string]any{"op": "calendar_events", "session": session, "calendar": "cal1"}
	if extra["since"] == nil {
		request["start_ms"], request["end_ms"] = december, january
	}
	for key, value := range extra {
		request[key] = value
	}
	return result(t, call(t, request))
}

func newDiaryFor(t *testing.T) (*diary, map[string]any) {
	t.Helper()
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	return newDiary(f, f.account("alice")), session
}

func TestCalendarsAreListed(t *testing.T) {
	d, session := newDiaryFor(t)
	rows := result(t, call(t, map[string]any{"op": "calendars", "session": session}))["calendars"].([]any)
	if len(rows) != 2 {
		t.Fatalf("calendars = %v", rows)
	}
	home := rows[0].(map[string]any)
	for key, want := range map[string]any{
		"id": "cal1", "name": "Home", "description": "At home", "color": "#7272a7", "kind": "personal", "owner": d.account.address.Email,
		"address": d.account.address.Email, "can_write": true, "is_hidden": false, "is_available": true,
	} {
		if home[key] != want {
			t.Errorf("%s = %v, want %v", key, home[key], want)
		}
	}
	if other := rows[1].(map[string]any); other["kind"] != "holidays" || other["can_write"] != false {
		t.Errorf("holidays = %v", other)
	}
	d.rawFlags = 4
	rows = result(t, call(t, map[string]any{"op": "calendars", "session": session}))["calendars"].([]any)
	if rows[0].(map[string]any)["is_available"] != false {
		t.Error("a calendar that needs a reset is not available")
	}
}

func TestCalendarEventIsJoinedFromItsParts(t *testing.T) {
	d, session := newDiaryFor(t)
	email, ring := d.account.address.Email, d.account.addrKR
	event := d.add("ev1", "u1@example.org", 0, "Dinner", "DTSTART;TZID=Europe/Zurich:20261224T190000", "DTEND;TZID=Europe/Zurich:20261224T210000",
		"ORGANIZER;CN=Alice:mailto:"+email, "SEQUENCE:1")
	event["CalendarEvents"] = []any{d.part(ring, email, "UID:u1@example.org", "DTSTAMP:20261201T000000Z", "STATUS:CONFIRMED", "TRANSP:OPAQUE")}
	packet, parts := d.sealedParts(d.calKR, ring, email,
		vevent("UID:u1@example.org", "SUMMARY:Dinner", "LOCATION:Kitchen"),
		vevent("UID:u1@example.org", "ATTENDEE;CN=Bob;X-PM-TOKEN=tok1;PARTSTAT=ACCEPTED:mailto:bob@example.org",
			"ATTENDEE;CN=\"Example; Cleo\";X-PM-TOKEN=tok2:mailto:cleo@example.org", "ATTENDEE;PARTSTAT=ACCEPTED;X-PM-TOKEN=tok3:mailto:dan@example.org"))
	event["SharedKeyPacket"] = packet
	event["SharedEvents"] = []any{event["SharedEvents"].([]map[string]any)[0], parts[0]}
	event["AttendeesEvents"] = []any{parts[1]}
	event["AttendeesInfo"] = map[string]any{"Attendees": []any{map[string]any{"Token": "tok1", "Status": 0}}, "MoreAttendees": 1}
	event["ID"] = "crowded"
	d.inRange = map[string]int{"crowded": 0}
	event["Color"] = "#3cbb3a"

	reply := listEvents(t, session, nil)
	if reply["event_id"] != "mv0" || reply["next_cursor"] != nil || reply["changes"] != nil || reply["calendar"] != "cal1" {
		t.Fatalf("reply = %v", reply)
	}
	row := rowsByID(t, reply["events"])["crowded"]
	want := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:" + calendarProductID, "BEGIN:VEVENT", "UID:u1@example.org",
		"DTSTAMP:20261201T000000Z", "DTSTART;TZID=Europe/Zurich:20261224T190000", "DTEND;TZID=Europe/Zurich:20261224T210000",
		"ORGANIZER;CN=Alice:mailto:" + email, "SEQUENCE:1", "SUMMARY:Dinner", "LOCATION:Kitchen", "STATUS:CONFIRMED", "TRANSP:OPAQUE",
		"ATTENDEE;CN=Bob;PARTSTAT=NEEDS-ACTION:mailto:bob@example.org", "ATTENDEE;CN=\"Example; Cleo\";PARTSTAT=DECLINED:mailto:cleo@example.org",
		"ATTENDEE:mailto:dan@example.org", "BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:-PT15M", "END:VALARM",
		"END:VEVENT", "END:VCALENDAR", ""}, "\r\n")
	if row["ical"] != want {
		t.Fatalf("ical = %q\nwant   %q", row["ical"], want)
	}
	if row["signature"] != "verified" || !slices.Equal(stringsOf(t, row["signed_by"]), []string{email}) || row["code"] != nil ||
		row["color"] != "#3cbb3a" || row["recurrence_ms"] != nil || row["uid"] != "u1@example.org" {
		t.Fatalf("row = %v", row)
	}
}

func TestCalendarEventReminders(t *testing.T) {
	d, session := newDiaryFor(t)
	allDay := d.add("allday", "u1", 2, "Holiday", "DTSTART;VALUE=DATE:20261225")
	allDay["FullDay"] = 1
	silent := d.add("silent", "u2", 0, "Quiet", "DTSTART:20261224T190000Z")
	silent["Notifications"] = []any{}
	own := d.add("own", "u3", 0, "Own", "DTSTART:20261224T190000Z")
	own["Notifications"] = []any{map[string]any{"Type": 1, "Trigger": "-P1D"}, map[string]any{"Type": 1, "Trigger": "-PT\r\nX:1"}, map[string]any{"Type": 1, "Trigger": "PT"}}
	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	for id, want := range map[string][]string{"allday": {"TRIGGER:-PT9H"}, "silent": nil, "own": {"TRIGGER:-P1D"}} {
		var got []string
		for line := range strings.SplitSeq(rows[id]["ical"].(string), "\r\n") {
			if strings.HasPrefix(line, "TRIGGER") {
				got = append(got, line)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s has reminders %v, want %v", id, got, want)
		}
	}
}

// The range query does not return an occurrence that was moved out of the
// range, nor the rule of one that was moved into it. Without them a caller
// shows an occurrence that is no longer there, or cannot place one.
func TestCalendarSeriesComeWholeWithTheirExceptions(t *testing.T) {
	d, session := newDiaryFor(t)
	rule := "FREQ=WEEKLY;UNTIL=20270301T000000Z"
	series := d.add("series", "weekly", 1, "Choir", "DTSTART:20261103T180000Z", "RRULE:"+rule, "EXDATE:20261215T180000Z")
	series["RRule"] = rule
	moved := d.add("movedout", "weekly", -1, "Choir (later)", "DTSTART:20270110T180000Z", "RECURRENCE-ID:20261222T180000Z")
	moved["RecurrenceID"] = 1_797_962_400
	inside := d.add("inside", "monthly", 0, "Moved in", "DTSTART:20261230T180000Z", "RECURRENCE-ID:20270105T180000Z")
	inside["RecurrenceID"] = 1_799_172_000
	outside := d.add("outside", "monthly", -1, "Monthly", "DTSTART:20270105T180000Z", "RRULE:FREQ=MONTHLY")
	outside["RRule"] = "FREQ=MONTHLY"
	d.add("single", "one", 0, "Once", "DTSTART:20261224T190000Z")

	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	if len(rows) != 5 {
		t.Fatalf("rows = %v", rows)
	}
	if got := rows["series"]["ical"].(string); !strings.Contains(got, "RRULE:"+rule+"\r\n") || !strings.Contains(got, "EXDATE:20261215T180000Z\r\n") {
		t.Fatalf("series = %q", got)
	}
	if row := rows["movedout"]; row["uid"] != "weekly" || row["recurrence_ms"] != float64(1_797_962_400_000) || !strings.Contains(row["ical"].(string), "RECURRENCE-ID:20261222T180000Z\r\n") {
		t.Fatalf("the exception that moved out = %v", row)
	}
	if rows["outside"] == nil || rows["inside"] == nil {
		t.Fatal("an exception came without its series")
	}
	byUID := 0
	for _, query := range d.queries {
		if query.Get("UID") != "" {
			byUID++
		}
	}
	if byUID != 2 {
		t.Fatalf("%d series queries, want one for each series and none for a single event", byUID)
	}
}

func TestCalendarSignaturesAreReported(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	f.user("bob")
	session := loginAs(t, "alice")
	d := newDiary(f, f.account("alice"))
	bob := f.account("bob")
	stranger := newRing(t, "mallory@example.org")
	start := "DTSTART:20261224T190000Z"
	sharedBy := func(id string, ring *crypto.KeyRing, author string) {
		event := d.add(id, id, 0, "x", start)
		packet, parts := d.sealedParts(d.calKR, ring, author, vevent("UID:"+id, "SUMMARY:Lunch"))
		event["SharedKeyPacket"] = packet
		event["SharedEvents"] = []any{d.part(ring, author, "UID:"+id, start), parts[0]}
	}
	d.add("own", "own", 0, "Lunch", start)
	sharedBy("bobs", bob.addrKR, bob.address.Email)
	sharedBy("forged", stranger, d.account.address.Email)
	sharedBy("impostor", stranger, bob.address.Email)
	sharedBy("nobody", stranger, "nobody@proton.local")
	subscribed := d.add("subscribed", "subscribed", 0, "x", start)
	subscribed["SharedEvents"] = []any{map[string]any{"Type": 0, "Data": vevent("UID:subscribed", start, "SUMMARY:Match"), "Signature": nil, "Author": ""}}
	// An unsigned part must not replace what is signed.
	overlaid := d.add("overlaid", "overlaid", 0, "Real", start)
	overlaid["CalendarEvents"] = []any{map[string]any{"Type": 0, "Data": vevent("UID:evil", "DTSTART:20200101T000000Z", "LOCATION:Trap"), "Signature": nil}}

	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	for id, want := range map[string]struct {
		signature string
		signers   []string
		unsigned  []string
	}{
		"own":        {"verified", []string{d.account.address.Email}, []string{}},
		"bobs":       {"other_signer", []string{bob.address.Email}, []string{}},
		"forged":     {"invalid", []string{}, []string{"DTSTART", "SUMMARY", "UID"}},
		"impostor":   {"invalid", []string{}, []string{"DTSTART", "SUMMARY", "UID"}},
		"nobody":     {"missing", []string{}, []string{"DTSTART", "SUMMARY", "UID"}},
		"subscribed": {"missing", []string{}, []string{"DTSTART", "SUMMARY", "UID"}},
		"overlaid":   {"missing", []string{d.account.address.Email}, []string{"DTSTART", "LOCATION", "UID"}},
	} {
		row := rows[id]
		if row["signature"] != want.signature || !slices.Equal(stringsOf(t, row["signed_by"]), want.signers) || !slices.Equal(stringsOf(t, row["unsigned_fields"]), want.unsigned) {
			t.Errorf("%s = %v, want %v", id, row, want)
		}
	}
	if got := rows["overlaid"]["ical"].(string); !strings.Contains(got, start) || strings.Contains(got, "2020") || strings.Contains(got, "evil") || !strings.Contains(got, "LOCATION:Trap") {
		t.Fatalf("overlaid = %q", got)
	}
}

func TestCalendarEventsThatCannotBeReadStayVisible(t *testing.T) {
	d, session := newDiaryFor(t)
	email, ring := d.account.address.Email, d.account.addrKR
	stranger := newRing(t, "mallory@example.org")
	packet, parts := d.sealedParts(stranger, ring, email, vevent("UID:locked", "SUMMARY:Secret"))
	locked := d.add("locked", "locked", 0, "x", "DTSTART:20261224T190000Z")
	locked["SharedKeyPacket"] = packet
	locked["SharedEvents"] = []any{locked["SharedEvents"].([]map[string]any)[0], parts[0]}
	garbage := d.add("garbage", "garbage", 0, "x", "DTSTART:20261224T190000Z")
	garbage["SharedEvents"] = []any{map[string]any{"Type": 0, "Data": "nothing", "Author": ""}}
	// An invitation Proton added on its own is sealed for the address.
	packet, parts = d.sealedParts(ring, ring, email, vevent("UID:invited", "SUMMARY:Invited"))
	invited := d.add("invited", "invited", 0, "x", "DTSTART:20261224T190000Z")
	invited["SharedKeyPacket"], invited["AddressKeyPacket"], invited["AddressID"] = nil, packet, d.account.address.ID
	invited["SharedEvents"] = []any{invited["SharedEvents"].([]map[string]any)[0], parts[0]}

	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	if row := rows["locked"]; row["code"] != "decryption_failed" || !strings.Contains(row["ical"].(string), "DTSTART:20261224T190000Z") {
		t.Errorf("locked = %v", row)
	}
	if row := rows["garbage"]; row["code"] != "content_invalid" || row["ical"] != nil || row["signature"] != "missing" {
		t.Errorf("garbage = %v", row)
	}
	if row := rows["invited"]; row["code"] != nil || !strings.Contains(row["ical"].(string), "SUMMARY:Invited") {
		t.Errorf("invited = %v", row)
	}

	d.sealedFor = stranger
	reply := call(t, map[string]any{"op": "calendar_events", "session": session, "calendar": "cal1", "start_ms": december, "end_ms": january})
	if errorCode(t, reply) != "calendar_unavailable" || reply["error"].(map[string]any)["session"] == nil {
		t.Errorf("a calendar whose key does not open = %v", reply)
	}
	reply = call(t, map[string]any{"op": "calendar_events", "session": session, "calendar": "absent", "start_ms": december, "end_ms": january})
	if errorCode(t, reply) != "calendar_not_found" {
		t.Errorf("an unknown calendar = %v", reply)
	}
}

func TestCalendarRangePages(t *testing.T) {
	d, session := newDiaryFor(t)
	template := d.add("t", "t", -1, "x", "DTSTART:20261224T190000Z")
	d.events = nil
	for i := range 230 {
		event := map[string]any{}
		for key, value := range template {
			event[key] = value
		}
		id := fmt.Sprintf("e%d", i)
		event["ID"], event["UID"] = id, id
		d.events = append(d.events, event)
		d.inRange[id] = i % 2 * 3
	}
	seen := map[string]bool{}
	extra := map[string]any{}
	replies := 0
	for {
		reply := listEvents(t, session, extra)
		replies++
		for id := range rowsByID(t, reply["events"]) {
			if seen[id] {
				t.Fatalf("%s came twice", id)
			}
			seen[id] = true
		}
		if (reply["event_id"] != nil) != (replies == 1) {
			t.Fatalf("reply %d has event id %v", replies, reply["event_id"])
		}
		if reply["next_cursor"] == nil {
			break
		}
		extra["cursor"] = reply["next_cursor"]
	}
	if len(seen) != 230 || replies < 2 || replies > 4 {
		t.Fatalf("%d events in %d replies", len(seen), replies)
	}
	if query := d.queries[0]; query.Get("Start") != strconv.FormatInt(december/1000, 10) || query.Get("End") != strconv.FormatInt(january/1000, 10) || query.Get("Timezone") != "UTC" {
		t.Fatalf("query = %v", query)
	}
}

func TestCalendarChangesFollowTheCalendarsOwnLog(t *testing.T) {
	d, session := newDiaryFor(t)
	d.add("kept", "u1", 0, "Kept", "DTSTART:20261224T190000Z")
	item := func(id string, action int) any {
		return map[string]any{"ID": id, "Action": action, "Event": map[string]any{}}
	}
	d.log = []map[string]any{
		{"CalendarEvents": []any{item("kept", 2), item("gone", 1)}},
		{"CalendarEvents": []any{item("gone", 0), item("vanished", 2)}},
	}
	reply := listEvents(t, session, map[string]any{"since": "mv0"})
	changes := reply["changes"].(map[string]any)
	if reply["event_id"] != "mv2" || changes["refresh"] != false || changes["more"] != false ||
		!slices.Equal(stringsOf(t, changes["deleted"]), []string{"gone", "vanished"}) || len(reply["events"].([]any)) != 0 {
		t.Fatalf("reply = %v", reply)
	}
	if row := rowsByID(t, changes["updated"])["kept"]; row["signature"] != "verified" || !strings.Contains(row["ical"].(string), "SUMMARY:Kept") {
		t.Fatalf("updated = %v", changes["updated"])
	}
	d.log = append(d.log, map[string]any{"Refresh": 1})
	for _, since := range []string{"mv2", "stale"} {
		reply := listEvents(t, session, map[string]any{"since": since})
		if reply["changes"].(map[string]any)["refresh"] != true || reply["event_id"] != "mv3" {
			t.Errorf("since %s = %v", since, reply)
		}
	}
	reply = call(t, map[string]any{"op": "calendar_events", "session": session, "calendar": "absent", "since": "mv0"})
	if errorCode(t, reply) != "calendar_not_found" {
		t.Errorf("an unknown calendar = %v", reply)
	}
}

func TestCalendarRequestsAreCheckedBeforeAnyNetwork(t *testing.T) {
	session := `"session":{"login":"a","user_id":"u","uid":"x","access_token":"t","refresh_token":"r","key_pass":""}`
	head := `{"version":1,"op":"calendar_events",` + session
	for raw, want := range map[string]string{
		`{"version":1,"op":"calendars"}`:                                  "session_invalid",
		`{"version":1,"op":"calendars",` + session + `,"x":1}`:            "invalid_request",
		`{"version":1,"op":"calendar_events","calendar":"c","since":"a"}`: "session_invalid",
		head + `}`:                                                           "invalid_request",
		head + `,"calendar":"c"}`:                                            "invalid_request",
		head + `,"calendar":"c","start_ms":0}`:                               "invalid_request",
		head + `,"calendar":"c","start_ms":0,"since":"a"}`:                   "invalid_request",
		head + `,"calendar":"c","since":"a","cursor":"0-0"}`:                 "invalid_request",
		head + `,"calendar":"c/d","since":"a"}`:                              "invalid_id",
		head + `,"calendar":"c","since":"a/b"}`:                              "invalid_id",
		head + `,"calendar":"c","start_ms":2000,"end_ms":2000}`:              "invalid_range",
		head + `,"calendar":"c","start_ms":-1,"end_ms":2000}`:                "invalid_range",
		head + `,"calendar":"c","start_ms":0,"end_ms":40000000000}`:          "invalid_range",
		head + `,"calendar":"c","start_ms":0,"end_ms":9000000000000000000}`:  "invalid_range",
		head + `,"calendar":"c","start_ms":0,"end_ms":2000,"cursor":"4-0"}`:  "invalid_page",
		head + `,"calendar":"c","start_ms":0,"end_ms":2000,"cursor":"0--1"}`: "invalid_page",
	} {
		if got := codeOf(t, raw); got != want {
			t.Errorf("%s = %q, want %q", raw, got, want)
		}
	}
}

func TestAnInviteesDeletionsJoinTheOrganizers(t *testing.T) {
	line := func(name, value string) contentLine { return contentLine{name: name, value: value} }
	lines, _ := joinParts([]eventPart{
		{signature: signatureMissing, lines: []contentLine{line("SUMMARY", "unsigned"), line("STATUS", "CONFIRMED")}},
		{signature: signatureOther, lines: []contentLine{line("SUMMARY", "signed"), line("EXDATE", "1"), line("EXDATE", "2")}},
		{signature: signatureVerified, lines: []contentLine{line("EXDATE", "2"), line("EXDATE", "3")}},
	})
	var got []string
	for _, line := range lines {
		got = append(got, line.String())
	}
	if want := []string{"EXDATE:2", "EXDATE:3", "SUMMARY:signed", "EXDATE:1", "STATUS:CONFIRMED"}; !slices.Equal(got, want) {
		t.Fatalf("joined = %q, want %q", got, want)
	}
}

// An event's content is limited to maxEventBytes: the limit itself is still
// read, one byte more is refused and the code says why.
func TestCalendarEventSizeLimitIsExact(t *testing.T) {
	d, session := newDiaryFor(t)
	build := func(id string, size int) {
		const head = "X-PAD:"
		text := vevent("UID:"+id, "DTSTART:20261224T190000Z", head)
		pad := strings.Repeat("a", size-len(text))
		event := d.add(id, id, 0, "x")
		event["SharedEvents"] = []any{map[string]any{"Type": 0, "Data": strings.Replace(text, head, head+pad, 1), "Author": ""}}
	}
	build("atlimit", maxEventBytes)
	build("overlimit", maxEventBytes+1)
	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	if row := rows["atlimit"]; row["code"] != nil || row["ical"] == nil {
		t.Errorf("an event of exactly %d bytes = code %v, ical present: %v", maxEventBytes, row["code"], row["ical"] != nil)
	}
	if row := rows["overlimit"]; row["code"] != "event_too_large" || row["ical"] != nil {
		t.Errorf("an event of %d bytes = code %v, ical present: %v", maxEventBytes+1, row["code"], row["ical"] != nil)
	}
}

// An event without a start is content_invalid, unless a part already said
// what is wrong with it.
func TestCalendarEventWithoutStartSaysWhy(t *testing.T) {
	d, session := newDiaryFor(t)
	email, ring := d.account.address.Email, d.account.addrKR
	startless := d.add("startless", "startless", 0, "x")
	startless["SharedEvents"] = []any{d.part(ring, email, "UID:startless", "SUMMARY:No start")}
	stranger := newRing(t, "mallory@example.org")
	packet, parts := d.sealedParts(stranger, ring, email, vevent("UID:locked", "SUMMARY:Secret"))
	locked := d.add("locked", "locked", 0, "x")
	locked["SharedKeyPacket"] = packet
	locked["SharedEvents"] = []any{parts[0]}
	rows := rowsByID(t, listEvents(t, session, nil)["events"])
	if row := rows["startless"]; row["code"] != "content_invalid" || row["ical"] != nil {
		t.Errorf("startless = %v", row)
	}
	if row := rows["locked"]; row["code"] != "decryption_failed" || row["ical"] != nil {
		t.Errorf("locked = %v", row)
	}
}

// An event carries at most 20 reminders of the calendar's own.
func TestCalendarEventReminderCountIsCapped(t *testing.T) {
	d, session := newDiaryFor(t)
	event := d.add("many", "many", 0, "x", "DTSTART:20261224T190000Z")
	var reminders []any
	for i := range 25 {
		reminders = append(reminders, map[string]any{"Type": 1, "Trigger": fmt.Sprintf("-PT%dM", i+1)})
	}
	event["Notifications"] = reminders
	row := rowsByID(t, listEvents(t, session, nil)["events"])["many"]
	if got := strings.Count(row["ical"].(string), "BEGIN:VALARM"); got != 20 {
		t.Errorf("an event with 25 reminders has %d", got)
	}
}
