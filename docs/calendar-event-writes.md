# Decision record: writing calendar events

Status: researched, not implemented
([#129](https://github.com/tuna-os/proton-unofficial-sdk/issues/129)).
**Nothing here has been verified against a live account.** It is what Proton's
web client does in its source; what the server accepts, requires or does on
its own is marked *unverified*.

## Decision

Carry the request in this library, using go-proton-api's request hooks and
gopenpgp. Offer the calls upstream later, without waiting for them. Start with
creating, updating and deleting one event without attendees or repetition.

## Sources

`WC:` is [ProtonMail/WebClients at
`321ec530`](https://github.com/ProtonMail/WebClients/tree/321ec53056fdbc409cdcb03358eb3f0ecf9df04e),
with these prefixes:

- `shared` = `packages/shared/lib`
- `cal` = `packages/calendar`
- `app` = `applications/calendar/src/app/containers/calendar`

Other paths are in this repository. Most of the event code is in `cal`, not in
`shared/calendar`.

## 1. The request

`PUT calendar/v1/{calendarID}/events/sync`
(`WC:shared/api/calendars.ts`, `syncMultipleEvents`), body
`SyncMultipleEventsData` (`WC:shared/interfaces/calendar/Api.ts`):

```
{ MemberID, IsImport?, Events: [ entry, ... ] }
create: { Overwrite: 0, Event: {...} }
update: { ID, Event: {...} }
delete: { ID, DeletionReason: 0 }      // 1 when moving to another calendar
```

`MemberID` is the account's own membership of the calendar. The reply is
`{ Responses: [ { Index, Response: { Code, Event?, Error? } } ] }`, so each
entry succeeds or fails by itself inside a successful request
(`SyncMultipleApiResponse`, same file). A success per entry is code 1000
(`WC:shared/constants.ts`, `SINGLE_SUCCESS`).

### Fields of `Event`

From `WC:app/getSyncMultipleEventsPayload.ts` and `WC:cal/formatData.ts`:

| field | create | update in the same calendar |
|---|---|---|
| `SharedKeyPacket` | yes | no |
| `SharedEventContent` | signed and encrypted cards | the same two |
| `CalendarKeyPacket` | only with an encrypted calendar card | no |
| `CalendarEventContent` | the calendar cards that exist | the same |
| `AttendeesEventContent` | only with attendees | the same |
| `Attendees` | `[{Token, Status, Comment}]`, `[]` without | the same |
| `Notifications` | `null` (calendar defaults) or `[{Type, Trigger}]` | the same |
| `Color` | string or `null` | the same |
| `VideoConferencingData` | `null` or `{MeetEncryptedTitle}` | the same |
| `Permissions` | 1 | 1 |
| `IsPersonalSingleEdit` | boolean | kept or changed |
| `IsOrganizer`, `IsBreakingChange` | no | 0 or 1 |
| `AddedProtonAttendees`, `RemovedAttendeeAddresses`, `CancelledOccurrenceContent` | when attendees change | when attendees change |

### Which property goes in which card

Card types are 0 clear, 1 encrypted, 2 signed, 3 both
(`WC:shared/calendar/constants.ts`, `CALENDAR_CARD_TYPE` and the `*_FIELDS`
lists; `WC:cal/veventHelper.ts`, `getVeventParts`).

| card | type | properties (all cards also carry `UID`, `DTSTAMP`) |
|---|---|---|
| shared signed | 2 | `DTSTART`, `DTEND`, `RECURRENCE-ID`, `RRULE`, `EXDATE`, `ORGANIZER`, `SEQUENCE`, `X-PM-CONFERENCE-ID` |
| shared encrypted | 3 | `CREATED`, `DESCRIPTION`, `SUMMARY`, `LOCATION`, `X-PM-CONFERENCE-URL`, **and every property not listed in this table** |
| calendar signed | 2 | `EXDATE`, `STATUS`, `TRANSP` |
| calendar encrypted | 3 | `COMMENT` |
| attendees encrypted | 3 | `ATTENDEE` (with `X-PM-TOKEN`, without `PARTSTAT`) |

Both shared cards are always sent. A calendar or attendees card with nothing
but `UID` and `DTSTAMP` is left out. `COLOR` and `VALARM` are in no card: they
travel as `Color` and `Notifications`. A personal part is computed but not
sent (`WC:cal/serialize.ts`).

Each card is a `VCALENDAR` around one `VEVENT`, with CRLF line ends and a
`PRODID` (`WC:cal/veventHelper.ts`, `toResult`; `WC:cal/helper.ts`, `wrap`).

### Keys and signatures

From `WC:cal/serialize.ts`, `WC:shared/calendar/crypto/encrypt.ts` and
`WC:cal/crypto/keys/helpers.ts` (`getCreationKeys`):

- **Signing key:** the primary key of the member's *address*, for every card.
  The calendar key signs nothing.
- **Encryption key:** the calendar's *primary* key (public half), which wraps
  the session keys.
- **Shared session key:** encrypts the shared and attendees cards; wrapped as
  `SharedKeyPacket`. It is also what invited people get (section 2).
- **Calendar session key:** encrypts the calendar card; wrapped as
  `CalendarKeyPacket`.
- **Update:** both session keys are recovered from the stored key packets and
  reused. No new packet is sent, so no one who holds the shared key loses
  access. When an update adds the first `COMMENT` to an event with no
  `CalendarKeyPacket`, the web client would make a key and not send it: refuse
  that case.
- **Signed card (2):** `Data` is the plain text, `Signature` an armored
  detached signature.
- **Encrypted card (3):** `Data` is the base64 data packet alone, without the
  key packet; `Signature` is detached, **over the plain text**, and is not
  inside the message. `Author` is not sent.
- **Binary signatures:** the web client signs the UTF-8 bytes (`binaryData`),
  not text. Do not copy `sealCard` in `protonsdk/vcard.go`, which signs in text
  mode for contacts.

Delete sends only the id and the reason: no card, no signature.

## 2. What goes beyond a single event

### Repeating events and single occurrences

A series is one event with `RRULE`. A changed occurrence is a further event
with the same `UID`, a `RECURRENCE-ID` and no `RRULE` or `EXDATE`
(`WC:app/recurrence/createSingleRecurrence.ts`). The choices map to sync
entries as follows (`WC:app/eventActions/getSaveRecurringEventActions.ts` and
`getDeleteRecurringEventActions.ts`):

| action | entries |
|---|---|
| change one occurrence, first time | create the occurrence; also update the series if it has no `SEQUENCE` |
| change it again | update the occurrence |
| delete one occurrence | update the series with an `EXDATE`; delete the occurrence's event if it has one |
| change this and following | update the series to end before it; create a new series with a new `UID` (`<old>_R<start>@...`); delete later changed occurrences |
| delete this and following | shorten the series (`COUNT` or `UNTIL`); delete later changed occurrences |
| change all | update the series; delete changed occurrences, or merge the change into them, depending on what changed |
| delete all | delete the series and every changed occurrence |

`SEQUENCE` goes up when times change or the rule stops being a subset of the
old one (`WC:app/eventActions/sequence.ts`); the server is said to complain
otherwise (comment in the recurring-save file, *unverified*). Supported rules
are limited (`WC:cal/recurrence/rrule.ts`, `getIsRruleSupported`). These
entries travel in one request but are answered one by one, so a partial
failure can leave a series half-changed.

### Attendees and invitations

- Each attendee has `X-PM-TOKEN`, hex SHA-1 of `UID` followed by the canonical
  address (`WC:cal/attendees.ts`, `generateAttendeeToken`). Canonical forms
  come from `GET core/v4/addresses/canonical`
  (`WC:shared/api/addresses.ts`). `Status` is 0 needs action, 1 tentative,
  2 declined, 3 accepted.
- For an invited Proton address, the shared session key is also encrypted to
  that address's public key: `AddedProtonAttendees:
  [{Email, AddressKeyPacket}]`
  (`WC:app/eventActions/inviteActions.ts`).
- **The sync request is not the invitation.** The web client separately mails
  an `.ics` (`REQUEST` or `CANCEL`) carrying `X-PM-SHARED-EVENT-ID` and
  `X-PM-SESSION-KEY` (same file, `createIcsInvites`). A new invitation first
  creates the event without attendees, to get `SharedEventID` and the key,
  mails, then updates it (`getSaveEventActionsHelpers.ts`,
  `createIntermediateEvent`).
- Answering is a different route,
  `PUT .../events/{id}/attendees/{attendeeID}` with
  `{Status, UpdateTime, Comment}`, plus a mailed reply. A comment is encrypted
  with the shared session key and signed with the context
  `calendar.rsvp.comment.<UID>` (`WC:shared/calendar/crypto/helpers.ts`).
- An auto-added invitation (`AddressKeyPacket`) has its shared key wrapped to
  the address. The web client re-wraps it to the calendar key with
  `PUT .../events/{id}/upgrade` (`WC:cal/sync/reencrypt.ts`).
- An attendee may not change shared cards. Their changes go through the
  personal and partstat routes, or `attendee_delete_single_edit`
  (`WC:shared/api/calendars.ts`).

### Reminders

`Notifications` entries are `{Type, Trigger}`: type 0 mail, 1 device; trigger
a relative iCalendar duration. `null` means the calendar's defaults and `[]`
none (`WC:cal/veventHelper.ts`, `toApiNotifications`). At most 10
(`WC:shared/calendar/constants.ts`, `MAX_NOTIFICATIONS`). Changing only
reminders and colour, including on someone else's invitation, is
`PUT .../events/{id}/personal` with `{Notifications, Color}`
(`WC:app/getUpdatePersonalEventPayload.ts`).

## 3. What go-proton-api lacks

In `vendor/github.com/ProtonMail/go-proton-api`:

- **Calls:** `calendar_event.go` only counts, lists and gets. There is none for
  sync, personal part, attendee answer, upgrade or canonical addresses.
- **Types:** `CalendarEvent` has no `AddressKeyPacket`, `AddressID`,
  `Notifications`, `Color` or `IsPersonalSingleEdit`. `protonsdk/ical.go`
  (`rawEvent`) already decodes most of what reading needs. There are no request
  types.
- **Primary key:** `CalendarKeys.Unlock` returns a keyring that has lost
  `CalendarKeyFlagPrimary`. Choose the key by flag, then `CalendarKey.Unlock`.
- **Test server:** `server/` has no calendar routes. Tests extend the fake in
  `protonsdk/fixture_test.go`.

No change to go-proton-api is needed to send the request. `addHooks`
(`protonsdk/api.go`) already reroutes a library call. A hook runs before resty
serialises the body
(`vendor/github.com/go-resty/resty/v2/client.go`, `execute`), so it can also set
the method to `PUT` and set the body. Authentication and token refresh stay the
library's.

One hazard: go-proton-api retries a request that got no response or a dropped
connection (`response.go`, `catchDialError`, `catchDropError`), so a create
can be sent twice. Whether the server refuses the second `UID` with
`Overwrite: 0` is *unverified*.

### Cryptographic steps

All exist; none needs code of our own.

| step | existing call |
|---|---|
| unlock address and calendar keys | `proton.Unlock`, `CalendarKey.Unlock`, `crypto.NewKeyRing` |
| new session key | `crypto.GenerateSessionKey` |
| wrap it to the calendar or an attendee | `KeyRing.EncryptSessionKey` |
| recover it from a stored packet | `KeyRing.DecryptSessionKey` |
| encrypt a card | `SessionKey.Encrypt(crypto.NewPlainMessage(bytes))` |
| sign a card | `KeyRing.SignDetached(crypto.NewPlainMessage(bytes))`, `GetArmored` |
| RSVP comment | `SessionKey.EncryptAndSignWithContext`, `crypto.NewSigningContext` |
| attendee token (a hash, not OpenPGP) | none in go-proton-api or gopenpgp; Go's `crypto/sha1` |

That packets from the vendored gopenpgp are accepted by the server and read by
Proton's apps is *unverified*.

## 4. Upstream or here

| option | for | against |
|---|---|---|
| Propose upstream and wait | no hook; shared maintenance | no date; upstream has no calendar writes or test routes to build on; a call alone still leaves the cards to us |
| **Carry it here** (recommended) | works with the pinned version; same pattern as calendar reads; small | we follow the web client's changes ourselves |

Posting upstream is the owner's decision; nothing has been posted.

## 5. First slice

Two operations, `calendar_event_save` (create without `id`, update with it) and
`calendar_event_delete`, for **one event with no attendees and no
repetition**.

- Refuse an input with `ATTENDEE`, `ORGANIZER`, `RRULE`, `RECURRENCE-ID` or
  `EXDATE`, and a stored event with any of them, attendees or an
  `AddressKeyPacket`. This applies to delete too: deleting a meeting without
  mailing a cancellation would mislead its guests.
- Require a calendar with `can_write`.
- Create: new `UID` (random, `...@proton.me`, `WC:cal/helper.ts`), `DTSTAMP`,
  `SEQUENCE:0`, `Notifications: null`, `Color: null`.
- Update: fetch the event first. As `contact_save` does, refuse one that cannot
  be read or whose signature is not `verified`, so that nothing is lost or
  newly signed. Keep `UID`, `Notifications`, `Color` and both session keys;
  raise `SEQUENCE` when times change.
- `VALARM` in the input is ignored in this slice, because events as read
  include the calendar's default reminders.
- Times are UTC, have a `TZID`, or are dates; `DTEND` of an all-day event is
  exclusive. Limits: title and location 255, description 3000, `UID` 191
  (`MAX_CHARS_API`).

Done when:

1. Tests against the fake server check the method, path and body of create,
   update and delete; decrypt each card with the fixture's keys; verify each
   binary signature; and see the card split of section 1.
2. A test reads a written event back through `calendar_events` with
   `signature: "verified"`.
3. A test shows an update reusing the session keys and sending no key packet.
4. Each refusal above, and a per-entry error in a successful reply, has a test
   and a documented error code.
5. The README documents both operations, and `docs/live-testing.md` has a step
   that creates, changes and deletes an event, checked in Proton's web app.

Later, in order: reminders and colour; repetition; answering invitations;
inviting.
