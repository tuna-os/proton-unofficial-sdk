# Changelog

All notable changes to this project are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/) (0.x: the API may still change).

## [Unreleased]

### Fixed

- `mark_read` and `delete` report `request_failed` for a message the server
  refused inside a successful reply, instead of reporting it applied.
  `save_draft` no longer says `replaced` for a draft that was kept, and
  `empty_folder` does not count a refused message as deleted (#141).
- `contact_save` no longer cuts the name it makes from `ORG` at an escaped
  semicolon, which left a dangling backslash in `FN` (#144).

## [0.1.7] - 2026-12-26

### Added

- `proton-helper` (and `Serve`) has a serve mode: after a first line
  `{"version":1,"op":"serve"}` it answers one request per stdin line until
  stdin closes, and reuses the resumed session and its unlocked keys for up
  to 10 minutes, so that only the first request pays for the resume. One-shot
  runs are unchanged.
- `contacts_sync`: every contact as one decrypted vCard with the result of
  its signature check, then changes from the event log (#119). Property
  lines are the cards' own, and `unverified_vcard` has those nobody signed.
- `contact_save` and `contact_delete`. A save writes the cards the way
  Proton's clients split them, keeps pinned keys and properties the caller
  left out because it does not know them, and refuses to sign a stored
  contact whose signature is missing or wrong. A delete reports an id as
  deleted only when the server confirms it.
- `calendars` and `calendar_events`: decrypted iCalendar for a range of
  dates, then changes. Repeating events come with their exceptions.
  Read-only.
- `events` replies have `contacts_changed` and `calendars_changed`, so that
  one poll covers mail, contacts and the list of calendars.
- Android: `contactsSync`, `saveContact`, `deleteContacts`, `calendars`,
  `calendarEvents` and `calendarChanges`. `events` has the two new flags;
  what `watch` emits is unchanged.
- Opt-in live test (`-tags live`), `cmd/proton-live-login` and
  `docs/live-testing.md` for verifying against a real account by hand.

### Changed

- `send` and `save_draft`: an attachment `cid` that is empty, is over 998
  bytes, has only one of its angle brackets, or has spaces, brackets, control
  or non-ASCII characters inside, is refused (`attachment_failed`). It used to
  be written into a malformed `Content-ID` header, or cleaned up or dropped
  silently. Use `null` for no `cid`.

- `send`: when the recipient's contact card has a key, a sending setting or an
  address that cannot be read, or does not name the recipient's address, the
  send is refused with the new code `contact_unreadable`
  (`ProtonErrorCode.CONTACT_UNREADABLE`). Such lines were skipped, or gave
  `send_failed` or `helper_failed`.

### Fixed

- `send` and `save_draft`: a `message_id` or `in_reply_to` with only one of
  its angle brackets (`<a@b`, `a@b>`), or a `message_id` in doubled brackets
  (`<<a@b>>`), is refused with `invalid_request`. It used to be accepted as
  `a@b`.

## [0.1.6] - 2026-12-14

### Changed

- Building needs Go 1.27.5 or newer (was 1.26.11). The `go` directive
  picks the standard library inside the AAR and the helper, and 1.27.5
  carries the fixes for GO-2026-7049, GO-2026-7051 and GO-2026-7052. With
  `GOTOOLCHAIN=local`, an older Go stops with a version error instead of
  building.
- `golang.org/x/net` 0.65.0 (was 0.63.0), `golang.org/x/crypto` 0.61.0
  (was 0.59.0), and `golang.org/x/mobile` at a newer commit. The Android
  artifact is built with Gradle 9.9.4 (was 9.9.3).

### Fixed

- `send`: a contact card that pins the recipient's key and also says not to
  encrypt to untrusted keys no longer gets cleartext when the key the API
  offers is the pinned one. The message is encrypted to that key and
  signed, as for any pinned contact: the setting is about keys the card
  does not pin. When such a card also asks for encryption and the API
  offers only other keys, the send is refused (`send_failed`); it used to
  go out in cleartext. A card that declines untrusted keys and does not
  ask for encryption still gets cleartext when its pinned key was replaced.

## [0.1.5] - 2026-12-05

### Added

- Header rows (`sync`, `changes`, `search`, `message`) have `sender_checks`:
  the names of the flags Proton's server set about the sender and the
  content of a mail (`dmarc_pass`, `spf_fail`, `dkim_fail`, `dmarc_fail`,
  `ham_manual`, `phishing_auto`, `phishing_manual`). They were dropped, so
  a caller could not warn about a mail whose sender failed DMARC or that
  Proton flagged as phishing. `ProtonMailHeader.senderChecks` is the Kotlin
  field.

### Changed

- gluon and `golang.org/x/mobile` moved to newer commits. The Android
  artifact is built with Kotlin 2.5.0 (was 2.4.21).

## [0.1.4] - 2026-11-24

### Changed

- The bundled libraries moved to current upstream: go-crypto 1.5.2-proton
  (was 1.4.1-proton), gopenpgp 2.11.1-proton (was 2.10.0-proton),
  go-message 0.18.2 (was 0.16.0), logrus 1.10.2 (was 1.9.4),
  `golang.org/x/net` 0.63.0 (was 0.61.0), `golang.org/x/crypto` 0.59.0
  (was 0.58.0), and go-proton-api, gluon and `golang.org/x/mobile` at
  newer commits. The Android artifact now asks for
  kotlinx-serialization-json 1.13.0 (was 1.12.0).

### Fixed

- `send`: when a contact card pins keys for a recipient and the API offers
  only other keys for that address, the send is refused (`send_failed`).
  It used to be encrypted to the API's key and reported as sent, so a key
  replaced on the key server (or published through WKD by whoever controls
  the recipient's domain) silently overrode the key the user had pinned.
  A card that declines encryption to keys it does not pin still gets
  cleartext.
- `send`: a pinned key the API still lists but no longer marks active,
  because its owner retired it as obsolete or compromised, is no longer
  encrypted to while the API marks another key active. The send is refused
  (`send_failed`) until the card pins an active key. It used to go out
  encrypted to the retired key, since any pinned key the API listed was
  taken before the API's own choice.
- `send`: a message whose HTML has a `head` start tag and no `head` end
  tag no longer reaches a plain-text recipient (PGP/Inline, or a contact
  set to plain) as an empty mail. The text after the head was dropped,
  while `send` reported success and the Sent copy looked complete.

## [0.1.3] - 2026-11-14

### Changed

- Building needs Go 1.26.11 or newer (was 1.26.1). The `go` directive
  picks the standard library inside the AAR and the helper, and 1.26.11 is
  the first 1.26 release with the published `crypto/x509`, `crypto/tls`
  and `net/http` fixes for paths this code calls. With `GOTOOLCHAIN=local`,
  an older Go now stops with a version error instead of building.

### Fixed

- `send`: a contact card whose signature does not verify against the
  account's keys now refuses the send (`send_failed`), and a card that
  spells the recipient's address in another case is applied. Both used to
  be read as "no settings", so mail to a contact whose card demands
  encryption to a pinned key could go out in cleartext under
  `delivery: "ordinary"`.

## [0.1.2] - 2026-11-07

### Added

- `search`: server-side search over message metadata — keyword, subject,
  sender, recipient, a date range, unread and starred — in a folder or
  label (All Mail by default), paged by cursor. The criteria go to
  Proton's own search parameters and every hit is re-checked on its
  metadata. Bodies and attachments are end-to-end encrypted and cannot be
  searched; the README says what can.
- Kotlin: `ProtonAccount.search` with `ProtonSearchQuery` and
  `ProtonSearchResult`.

## [0.1.1] - 2026-11-07

### Added

- `delete`: permanent delete of up to 50 ids, with per-id outcomes.
- `empty_folder`: empties Trash or Spam a page at a time, answering
  `more` when a large folder needs another run.
- `label`: adds or removes a user label on up to 50 ids.
- `save_draft`: writes an encrypted draft to Drafts, with attachments and
  threading, and deletes the draft it `replaces`.
- `create_folder`, `rename_folder`, `delete_folder` for user folders and
  labels, and the `folder_readonly` code for system folders.
- Kotlin: `ProtonAccount.delete`, `emptyFolder`, `label`, `saveDraft`,
  `createFolder`, `renameFolder`, `deleteFolder`, with `ProtonDraft`,
  `ProtonDraftResult`, `ProtonEmptyResult` and
  `ProtonErrorCode.FOLDER_READONLY`.
- Tests that the README's error-code table covers every code the Go
  library produces and matches the Kotlin `ProtonErrorCode` exactly.

### Changed

- `send` and `save_draft` share one draft-writing path; `send`'s
  behaviour and codes are unchanged.

## [0.1.0] - 2026-11-07

The first release, extracted with its history from the `hylki-proton`
helper of the Hylki mail client (`native/proton` in tuna-os/hylki-fork).

### Added

- `protonsdk`, the Go package holding every operation: SRP login with
  TOTP, mailbox passwords and human verification; folder, label and header
  sync with keyset paging, an id snapshot and event-log changes; decrypted
  RFC 5322 messages; mark read, star and move with per-id outcomes;
  end-to-end encrypted sending with threading and uncertain-submit probing;
  server-side logout. Exported as `Request`, `RequestBytes` and `Serve`.
- The `events` operation, the poll for watching an account: Proton has no
  push channel for third-party clients.
- `cmd/proton-helper`, the stdin/stdout front end, identical when installed
  as `hylki-proton`.
- `org.tunaos.proton:proton-sdk-android`: the package bound by gomobile for
  arm64-v8a and x86_64 (minSdk 24) with a Kotlin wrapper — typed results,
  a sealed `ProtonException`, a polling `watch` flow, and the
  session-rotation rules enforced by `ProtonAccount`.
- CI: gofmt, vet and tests on x86_64 and aarch64, a helper smoke test, the
  gomobile build, the wrapper's JVM tests, and releases with the AAR and a
  Maven repository zip.
