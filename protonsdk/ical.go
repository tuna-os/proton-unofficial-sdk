package protonsdk

// Calendar events as iCalendar. Proton keeps an event as several partial
// VEVENTs: what every member of the calendar sees, what belongs to this
// calendar's copy, the attendees, and older clients' personal alarms; some
// signed in clear, some encrypted. Which part holds what, how they join and
// how attendance and reminders are filled in follows Proton's web client
// (packages/shared/lib/calendar, GPL-3.0).

import (
	"encoding/base64"
	"errors"
	"regexp"
	"slices"
	"strings"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// maxEventBytes bounds one event's decrypted content.
const maxEventBytes = 1024 * 1024

const calendarProductID = "-//tuna-os//proton-unofficial-sdk//EN"

var errNotVEvent = errors.New("no VEVENT in the event part")

// rawEvent is a calendar event as the API gives it, with the fields the
// library's own type does not have.
type rawEvent struct {
	ID           string
	UID          string
	RecurrenceID *int64
	RRule        *string
	FullDay      int
	ModifyTime   int64
	LastEditTime int64
	Color        *string

	SharedKeyPacket   string
	CalendarKeyPacket string
	// An invitation Proton added on its own is encrypted to the invited
	// address instead of the calendar.
	AddressKeyPacket string
	AddressID        string

	SharedEvents    []proton.CalendarEventPart
	CalendarEvents  []proton.CalendarEventPart
	AttendeesEvents []proton.CalendarEventPart
	PersonalEvents  []proton.CalendarEventPart

	// Notifications is null when the calendar's defaults apply.
	Notifications *[]rawNotification
	AttendeesInfo struct {
		Attendees     []rawAttendee
		MoreAttendees int
	}
}

type rawNotification struct {
	Type    int
	Trigger string
}

// notificationDevice: a reminder the client shows. The other type is mail,
// which Proton's server sends by itself.
const notificationDevice = 1

type rawAttendee struct {
	Token  string
	Status proton.CalendarAttendeeStatus
}

// isRepeating: part of a series, as its rule or as a changed occurrence.
func (e *rawEvent) isRepeating() bool {
	return e.RecurrenceID != nil || e.RRule != nil && *e.RRule != ""
}

// parseVEvent returns the properties of the first VEVENT in text and, apart
// from them, the lines of its VALARMs.
func parseVEvent(text string) (lines, alarms []contentLine, err error) {
	all, _, ok := parseContentLines(text)
	if !ok {
		return nil, nil, errNotVEvent
	}
	var open []string
	inEvent := false
	for _, line := range all {
		switch line.name {
		case "BEGIN":
			name := strings.ToUpper(strings.TrimSpace(line.value))
			if !inEvent {
				inEvent = name == "VEVENT"
				continue
			}
			open = append(open, name)
			if len(open) == 1 && name == "VALARM" {
				alarms = append(alarms, contentLine{name: "BEGIN", value: "VALARM"})
			}
		case "END":
			if !inEvent {
				continue
			}
			if len(open) == 0 {
				return lines, alarms, nil
			}
			if len(open) == 1 && open[0] == "VALARM" {
				alarms = append(alarms, contentLine{name: "END", value: "VALARM"})
			}
			open = open[:len(open)-1]
		default:
			switch {
			case !inEvent:
			case len(open) == 0:
				lines = append(lines, line)
			case len(open) == 1 && open[0] == "VALARM":
				alarms = append(alarms, line)
			}
		}
	}
	return nil, nil, errNotVEvent
}

// eventPart is one part of an event, opened.
type eventPart struct {
	lines, alarms []contentLine
	signature     string
	signer        string
}

// authorKeys finds the keys an event's author signs with, and whether they
// are the account's own.
type authorKeys func(author string) (ring *crypto.KeyRing, isOwn bool)

type openEvent struct {
	ical       string
	signature  string
	signedBy   []string
	unsigned   []string
	code       string
	hasContent bool
}

// openCalendarEvent decrypts and checks an event's parts and joins them.
// calKR opens the calendar's own parts, addrKRs those of an invitation.
func openCalendarEvent(
	event *rawEvent, calKR *crypto.KeyRing, addrKRs map[string]*crypto.KeyRing,
	authors authorKeys, defaults []rawNotification,
) openEvent {
	var opened openEvent
	var parts []eventPart
	size := 0
	read := func(sources []proton.CalendarEventPart, packet string, ring *crypto.KeyRing) {
		for _, source := range sources {
			text := source.Data
			if source.Type&proton.CalendarEventTypeEncrypted != 0 {
				var err error
				if text, err = openEventPart(ring, packet, source.Data); err != nil {
					opened.code = "decryption_failed"
					continue
				}
			}
			if size += len(text); size > maxEventBytes {
				opened.code = "event_too_large"
				return
			}
			part := eventPart{signature: signatureMissing}
			var err error
			if part.lines, part.alarms, err = parseVEvent(text); err != nil {
				opened.code = "content_invalid"
				continue
			}
			if source.Type&proton.CalendarEventTypeSigned != 0 && strings.TrimSpace(source.Signature) != "" {
				ring, isOwn := authors(source.Author)
				part.signature = signatureMissing
				// Without a key there is nothing to check against: the
				// signature counts for nothing, but it is not wrong.
				if ring != nil {
					part.signature = verifyText(ring, text, source.Signature)
				}
				if part.signature == signatureVerified {
					part.signer = canonicalAddress(source.Author)
					if !isOwn {
						part.signature = signatureOther
					}
				}
			}
			parts = append(parts, part)
		}
	}
	sharedPacket, sharedRing := event.SharedKeyPacket, calKR
	if sharedPacket == "" && event.AddressKeyPacket != "" {
		sharedPacket, sharedRing = event.AddressKeyPacket, addrKRs[event.AddressID]
	}
	read(event.SharedEvents, sharedPacket, sharedRing)
	read(event.CalendarEvents, event.CalendarKeyPacket, calKR)
	read(event.AttendeesEvents, sharedPacket, sharedRing)
	read(event.PersonalEvents, "", nil)

	var check signatureCheck
	for _, part := range parts {
		check.add(part.signature, part.lines, []string{"UID", "DTSTAMP"})
		if part.signer != "" && !slices.Contains(opened.signedBy, part.signer) {
			opened.signedBy = append(opened.signedBy, part.signer)
		}
	}
	opened.signedBy = orEmpty(opened.signedBy)
	opened.signature, opened.unsigned = check.result()
	lines, alarms := joinParts(parts)
	// Without a start there is no event a calendar could show.
	if valueOf(lines, "DTSTART") == "" {
		if opened.code == "" {
			opened.code = "content_invalid"
		}
		return opened
	}
	opened.hasContent = true
	for i, line := range lines {
		if line.name == "ATTENDEE" {
			lines[i] = withAttendance(line, event.AttendeesInfo.Attendees)
		}
	}
	reminders := defaults
	if event.Notifications != nil {
		reminders, alarms = *event.Notifications, nil
	} else if len(alarms) > 0 {
		reminders = nil
	}
	opened.ical = formatEvent(lines, append(alarms, reminderLines(reminders)...))
	return opened
}

func openEventPart(ring *crypto.KeyRing, packet, data string) (string, error) {
	if ring == nil || ring.CountDecryptionEntities() == 0 {
		return "", errKeysMissing
	}
	if packet == "" {
		return decryptText(ring, data)
	}
	keyPacket, err := base64.StdEncoding.DecodeString(packet)
	if err != nil {
		return "", err
	}
	dataPacket, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", err
	}
	plain, err := ring.Decrypt(crypto.NewPGPSplitMessage(keyPacket, dataPacket).GetPGPMessage(), nil, crypto.GetUnixTime())
	if err != nil {
		return "", err
	}
	return string(plain.GetBinary()), nil
}

// joinParts makes one event of its parts. A property comes from one part
// only, a signed one before an unsigned one, so that nothing unsigned can
// replace what is signed. EXDATE is the exception: an invited person's own
// deletions of single occurrences stand beside the organizer's.
func joinParts(parts []eventPart) (lines, alarms []contentLine) {
	rank := func(part eventPart) int {
		return slices.Index([]string{signatureVerified, signatureOther, signatureMissing, signatureInvalid}, part.signature)
	}
	ordered := slices.Clone(parts)
	slices.SortStableFunc(ordered, func(a, b eventPart) int { return rank(a) - rank(b) })
	owner := map[string]int{}
	for i, part := range ordered {
		for _, line := range part.lines {
			if first, taken := owner[line.name]; taken && first != i {
				if line.name != "EXDATE" || slices.Contains(lines, line) {
					continue
				}
			} else {
				owner[line.name] = i
			}
			lines = append(lines, line)
		}
		alarms = append(alarms, part.alarms...)
	}
	return lines, alarms
}

var attendance = map[proton.CalendarAttendeeStatus]string{
	proton.CalendarAttendeeStatusPending: "NEEDS-ACTION",
	proton.CalendarAttendeeStatusMaybe:   "TENTATIVE",
	proton.CalendarAttendeeStatusNo:      "DECLINED",
	proton.CalendarAttendeeStatusYes:     "ACCEPTED",
}

// withAttendance fills in an attendee's answer, which the server keeps
// beside the event under the attendee's token. An answer it did not send is
// left out rather than guessed.
func withAttendance(line contentLine, attendees []rawAttendee) contentLine {
	token := line.param("X-PM-TOKEN")
	line = line.withParam("X-PM-TOKEN", "").withParam("PARTSTAT", "")
	if token == "" {
		return line
	}
	for _, attendee := range attendees {
		if attendee.Token == token {
			return line.withParam("PARTSTAT", attendance[attendee.Status])
		}
	}
	return line
}

var durationPattern = regexp.MustCompile(`^[+-]?P(\d{1,5}W|(\d{1,5}D)?(T(\d{1,5}H)?(\d{1,5}M)?(\d{1,5}S)?)?)$`)

func reminderLines(reminders []rawNotification) []contentLine {
	var lines []contentLine
	for _, reminder := range reminders {
		if reminder.Type != notificationDevice || !durationPattern.MatchString(reminder.Trigger) ||
			!strings.ContainsAny(reminder.Trigger, "0123456789") || len(lines) >= 5*20 {
			continue
		}
		lines = append(lines,
			contentLine{name: "BEGIN", value: "VALARM"},
			contentLine{name: "ACTION", value: "DISPLAY"},
			contentLine{name: "DESCRIPTION", value: "Reminder"},
			contentLine{name: "TRIGGER", value: reminder.Trigger},
			contentLine{name: "END", value: "VALARM"},
		)
	}
	return lines
}

func formatEvent(lines, alarms []contentLine) string {
	var out strings.Builder
	out.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:" + calendarProductID + "\r\nBEGIN:VEVENT\r\n")
	for _, line := range append(slices.Clone(lines), alarms...) {
		writeContentLine(&out, line)
	}
	out.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return out.String()
}
