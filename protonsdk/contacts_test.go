package protonsdk

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// addressBook answers the contact requests go-proton-api's test server has
// no routes for: the listing, the export, single contacts, writes and the
// contact part of the event log.
type addressBook struct {
	t  *testing.T
	mu sync.Mutex
	// contacts in the order the API lists them.
	contacts []proton.Contact
	// log is the event log after event "ev0"; step i leads to "ev<i+1>".
	log []map[string]any
	// refused ids fail inside a delete's successful reply.
	refused []string
	// createCode, when set, is the per-contact code of a create.
	createCode int
	requests   []string
	// onRequest runs before a request is answered.
	onRequest func(path string, query url.Values)
}

func newAddressBook(f *fixture) *addressBook {
	book := &addressBook{t: f.t}
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		return book.serve(w, r)
	})
	return book
}

func writeJSON(w http.ResponseWriter, status int, reply any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

func (b *addressBook) serve(w http.ResponseWriter, r *http.Request) bool {
	path, query := r.URL.Path, r.URL.Query()
	isContacts := strings.HasPrefix(path, "/contacts/v4")
	if !isContacts && !strings.HasPrefix(path, "/core/v4/events") {
		return false
	}
	if b.onRequest != nil {
		b.onRequest(path, query)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, r.Method+" "+path)
	body, _ := io.ReadAll(r.Body)
	missing := func() bool {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"Code": 2501, "Error": "server text"})
		return true
	}
	if !isContacts {
		if path == "/core/v4/events/latest" {
			writeJSON(w, 200, map[string]any{"Code": 1000, "EventID": fmt.Sprintf("ev%d", len(b.log))})
			return true
		}
		step, err := strconv.Atoi(strings.TrimPrefix(path, "/core/v4/events/ev"))
		if err != nil || step > len(b.log) {
			return missing()
		}
		reply := map[string]any{"Code": 1000, "EventID": fmt.Sprintf("ev%d", step), "Refresh": 0, "More": 0}
		if step < len(b.log) {
			for key, value := range b.log[step] {
				reply[key] = value
			}
			reply["EventID"] = fmt.Sprintf("ev%d", step+1)
			if step+1 < len(b.log) {
				reply["More"] = 1
			}
		}
		writeJSON(w, 200, reply)
		return true
	}
	page := func() []proton.Contact {
		number, _ := strconv.Atoi(query.Get("Page"))
		size, _ := strconv.Atoi(query.Get("PageSize"))
		start := min(number*size, len(b.contacts))
		return b.contacts[start:min(start+size, len(b.contacts))]
	}
	index := func(id string) int {
		return slices.IndexFunc(b.contacts, func(c proton.Contact) bool { return c.ID == id })
	}
	switch {
	case r.Method == http.MethodGet && path == "/contacts/v4/contacts":
		rows := []map[string]any{}
		for _, contact := range page() {
			rows = append(rows, map[string]any{"ID": contact.ID, "Name": contact.Name})
		}
		writeJSON(w, 200, map[string]any{"Code": 1000, "Contacts": rows, "Total": len(b.contacts)})
	case r.Method == http.MethodGet && path == "/contacts/v4/contacts/export":
		writeJSON(w, 200, map[string]any{"Code": 1000, "Contacts": page(), "Total": len(b.contacts)})
	case r.Method == http.MethodPut && path == "/contacts/v4/delete":
		var request proton.DeleteContactsReq
		_ = json.Unmarshal(body, &request)
		replies := []map[string]any{}
		for _, id := range request.IDs {
			code := 1000
			if at := index(id); slices.Contains(b.refused, id) || at < 0 {
				code = 2501
			} else {
				b.contacts = slices.Delete(b.contacts, at, at+1)
			}
			// Deleting a contact that is gone already succeeds.
			if !slices.Contains(b.refused, id) {
				code = 1000
			}
			replies = append(replies, map[string]any{"ID": id, "Response": map[string]any{"Code": code}})
		}
		writeJSON(w, 200, map[string]any{"Code": 1001, "Responses": replies})
	case r.Method == http.MethodPost && path == "/contacts/v4":
		var request proton.CreateContactsReq
		_ = json.Unmarshal(body, &request)
		if b.createCode != 0 {
			writeJSON(w, 200, map[string]any{"Code": 1001, "Responses": []map[string]any{
				{"Index": 0, "Response": map[string]any{"Code": b.createCode, "Error": "server text"}},
			}})
			return true
		}
		contact := proton.Contact{ContactCards: request.Contacts[0]}
		contact.ID = fmt.Sprintf("created%d", len(b.contacts))
		contact.ModifyTime = 1_700_000_000
		b.contacts = append(b.contacts, contact)
		writeJSON(w, 200, map[string]any{"Code": 1001, "Responses": []map[string]any{
			{"Index": 0, "Response": map[string]any{"Code": 1000, "Contact": map[string]any{"ID": contact.ID, "ModifyTime": contact.ModifyTime}}},
		}})
	default:
		at := index(strings.TrimPrefix(path, "/contacts/v4/"))
		if at < 0 {
			return missing()
		}
		if r.Method == http.MethodPut {
			var request proton.UpdateContactReq
			_ = json.Unmarshal(body, &request)
			b.contacts[at].Cards = request.Cards
			b.contacts[at].ModifyTime = 1_700_000_001
		}
		writeJSON(w, 200, map[string]any{"Code": 1000, "Contact": b.contacts[at]})
	}
	return true
}

func (b *addressBook) add(id string, cards ...*proton.Card) {
	contact := proton.Contact{ContactCards: proton.ContactCards{Cards: cards}}
	contact.ID, contact.Name, contact.ModifyTime = id, "Server "+id, 1_700_000_000
	b.contacts = append(b.contacts, contact)
}

func (b *addressBook) count(request string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, made := range b.requests {
		if made == request {
			n++
		}
	}
	return n
}

func card(lines ...string) string {
	return "BEGIN:VCARD\r\nVERSION:4.0\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VCARD\r\n"
}

func signedBy(t *testing.T, ring *crypto.KeyRing, text string) string {
	t.Helper()
	signature, err := ring.SignDetached(crypto.NewPlainMessageFromString(text))
	if err != nil {
		t.Fatal(err)
	}
	armored, err := signature.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	return armored
}

func signedCard(t *testing.T, ring *crypto.KeyRing, text string) *proton.Card {
	t.Helper()
	return &proton.Card{Type: proton.CardTypeSigned, Data: text, Signature: signedBy(t, ring, text)}
}

func encrypted(t *testing.T, ring *crypto.KeyRing, text string) string {
	t.Helper()
	message, err := ring.Encrypt(crypto.NewPlainMessageFromString(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	armored, err := message.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	return armored
}

func sealedCard(t *testing.T, ring *crypto.KeyRing, text string) *proton.Card {
	t.Helper()
	return &proton.Card{Type: proton.CardTypeEncrypted | proton.CardTypeSigned, Data: encrypted(t, ring, text), Signature: signedBy(t, ring, text)}
}

func newRing(t *testing.T, address string) *crypto.KeyRing {
	t.Helper()
	key, err := crypto.GenerateKey("Test", address, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	ring, err := crypto.NewKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func rowsByID(t *testing.T, value any) map[string]map[string]any {
	t.Helper()
	rows := map[string]map[string]any{}
	for _, row := range value.([]any) {
		row := row.(map[string]any)
		rows[row["id"].(string)] = row
	}
	return rows
}

func syncContacts(t *testing.T, session map[string]any, extra map[string]any) map[string]any {
	t.Helper()
	request := map[string]any{"op": "contacts_sync", "session": session}
	for key, value := range extra {
		request[key] = value
	}
	return result(t, call(t, request))
}

func TestContactsSyncOpensCardsAndSaysWhatTheirSignaturesAreWorth(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	stranger := newRing(t, "mallory@example.org")
	book := newAddressBook(f)

	head := card("UID:u1", "FN:Ada", "item1.EMAIL;PREF=1:ada@example.org")
	tampered := signedCard(t, own, head)
	tampered.Data = strings.Replace(head, "ada@", "eve@", 1)
	spaced := card("UID:u9", "FN:Trailing  ")
	book.add("good",
		signedCard(t, own, head),
		sealedCard(t, own, card("TEL:+41 00 000 00 00", `NOTE:one\, two\; three`)),
		&proton.Card{Type: proton.CardTypeClear, Data: card("CATEGORIES:Friends")})
	book.add("tampered", tampered)
	book.add("stranger", signedCard(t, stranger, head))
	book.add("unsigned", &proton.Card{Type: proton.CardTypeSigned, Data: head})
	book.add("cleartext", signedCard(t, own, head), &proton.Card{Type: proton.CardTypeClear, Data: card("CATEGORIES:Friends", "TEL:+41 11 111 11 11")})
	book.add("encryptedonly", signedCard(t, own, head), &proton.Card{Type: proton.CardTypeEncrypted, Data: encrypted(t, own, card("TEL:+41 22 222 22 22"))})
	book.add("locked", signedCard(t, own, head), sealedCard(t, stranger, card("TEL:+41 33 333 33 33")))
	book.add("garbage", signedCard(t, own, "not a card"))
	book.add("webclient", &proton.Card{Type: proton.CardTypeSigned, Data: spaced, Signature: signedBy(t, own, trimLineEnds(spaced))})

	reply := syncContacts(t, session, nil)
	if reply["event_id"] != "ev0" || reply["next_cursor"] != nil || reply["changes"] != nil || reply["total"] != float64(9) || len(reply["all_ids"].([]any)) != 9 {
		t.Fatalf("reply = %v", reply)
	}
	rows := rowsByID(t, reply["contacts"])
	for id, want := range map[string]struct {
		signature string
		code      any
		unsigned  []string
	}{
		"good":          {"verified", nil, []string{"CATEGORIES"}},
		"tampered":      {"invalid", nil, []string{"EMAIL", "FN", "UID"}},
		"stranger":      {"invalid", nil, []string{"EMAIL", "FN", "UID"}},
		"unsigned":      {"missing", nil, []string{"EMAIL", "FN", "UID"}},
		"cleartext":     {"missing", nil, []string{"CATEGORIES", "TEL"}},
		"encryptedonly": {"missing", nil, []string{"TEL"}},
		"locked":        {"verified", "decryption_failed", []string{}},
		"garbage":       {"verified", "content_invalid", []string{}},
		"webclient":     {"verified", nil, []string{}},
	} {
		row := rows[id]
		if row == nil {
			t.Fatalf("%s is hidden", id)
		}
		if row["signature"] != want.signature || row["code"] != want.code || !slices.Equal(stringsOf(t, row["unsigned_fields"]), want.unsigned) {
			t.Errorf("%s = %v, want %v", id, row, want)
		}
	}
	want := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:u1\r\nFN:Ada\r\nitem1.EMAIL;PREF=1:ada@example.org\r\n" +
		"TEL:+41 00 000 00 00\r\nNOTE:one\\, two\\; three\r\nCATEGORIES:Friends\r\nEND:VCARD\r\n"
	if got := rows["good"]["vcard"]; got != want {
		t.Fatalf("vcard = %q\nwant    %q", got, want)
	}
	if rows["good"]["uid"] != "u1" || rows["good"]["modified_ms"] != float64(1_700_000_000_000) {
		t.Fatalf("row = %v", rows["good"])
	}
}

func TestContactsSyncPagesWithoutLosingAContact(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	one := signedCard(t, own, card("UID:u", "FN:Same"))
	for i := range 430 {
		book.add(fmt.Sprintf("c%d", i), one)
	}

	first := syncContacts(t, session, nil)
	if len(first["contacts"].([]any)) != 200 || first["next_cursor"] != "4-430" || len(first["all_ids"].([]any)) != 430 {
		t.Fatalf("first page: %d contacts, cursor %v", len(first["contacts"].([]any)), first["next_cursor"])
	}
	seen := rowsByID(t, first["contacts"])
	// Deleting what was listed moves the rest up, across the page's edge.
	book.mu.Lock()
	book.contacts = book.contacts[60:]
	book.mu.Unlock()
	cursor := first["next_cursor"]
	for range 5 {
		next := syncContacts(t, session, map[string]any{"cursor": cursor})
		if next["event_id"] != nil || next["all_ids"] != nil {
			t.Fatalf("a later page must not hand out a newer event id: %v", next["event_id"])
		}
		for id, row := range rowsByID(t, next["contacts"]) {
			seen[id] = row
		}
		if cursor = next["next_cursor"]; cursor == nil {
			break
		}
	}
	if cursor != nil {
		t.Fatal("the listing does not end")
	}
	for i := range 430 {
		if seen[fmt.Sprintf("c%d", i)] == nil {
			t.Fatalf("c%d fell between two pages", i)
		}
	}
}

func TestContactsSyncFailsAPageWithAnIDItCannotReport(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	one := signedCard(t, own, card("UID:u", "FN:Same"))
	// Past the first reply's 200 contacts: the first call meets the bad id
	// only in all_ids, the second only in the export.
	for i := range 200 {
		book.add(fmt.Sprintf("c%d", i), one)
	}
	book.add("a/b", one)

	for name, request := range map[string]map[string]any{
		"all_ids": {"op": "contacts_sync", "session": session},
		"export":  {"op": "contacts_sync", "session": session, "cursor": "4-201"},
	} {
		if got := errorCode(t, call(t, request)); got != "invalid_id" {
			t.Errorf("%s: code = %v, want invalid_id", name, got)
		}
	}
}

func TestContactsSyncReplaysTheEventLog(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	book.add("kept", signedCard(t, own, card("UID:u1", "FN:Kept")))
	event := func(items ...any) map[string]any { return map[string]any{"Contacts": items} }
	item := func(id string, action int) any { return map[string]any{"ID": id, "Action": action} }
	book.log = []map[string]any{
		event(item("kept", 2), item("gone", 1)),
		{"Messages": []any{}},
		event(item("gone", 0), item("vanished", 2)),
		{"CalendarMembers": []any{item("m", 2)}},
	}

	reply := syncContacts(t, session, map[string]any{"since": "ev0"})
	changes := reply["changes"].(map[string]any)
	if reply["event_id"] != "ev4" || changes["refresh"] != false || changes["more"] != false ||
		!slices.Equal(stringsOf(t, changes["deleted"]), []string{"gone", "vanished"}) {
		t.Fatalf("reply = %v", reply)
	}
	updated := rowsByID(t, changes["updated"])
	if len(updated) != 1 || updated["kept"]["signature"] != "verified" {
		t.Fatalf("updated = %v", updated)
	}

	quiet := syncContacts(t, session, map[string]any{"since": "ev4"})
	if changes := quiet["changes"].(map[string]any); quiet["event_id"] != "ev4" || len(changes["updated"].([]any)) != 0 {
		t.Fatalf("a poll from the returned id must be quiet: %v", quiet)
	}

	// The events poll says that there is something to fetch.
	for since, want := range map[string][2]bool{"ev0": {true, true}, "ev3": {false, true}, "ev4": {false, false}} {
		poll := result(t, call(t, map[string]any{"op": "events", "session": session, "since": since}))
		if poll["contacts_changed"] != want[0] || poll["calendars_changed"] != want[1] {
			t.Errorf("events since %s = %v, want %v", since, poll, want)
		}
	}

	// An unknown id, a refresh for contacts, and one step that changes more
	// than is worth reading one by one all mean: list again.
	var many []any
	for i := range 2*maxChangedItems + 1 {
		many = append(many, item(fmt.Sprintf("m%d", i), 1))
	}
	book.log = append(book.log, map[string]any{"Refresh": 2}, event(many...))
	for _, since := range []string{"unknown", "ev4", "ev5"} {
		reply := syncContacts(t, session, map[string]any{"since": since})
		if changes := reply["changes"].(map[string]any); changes["refresh"] != true || reply["event_id"] != "ev6" {
			t.Errorf("since %s = %v", since, reply)
		}
	}
	if poll := result(t, call(t, map[string]any{"op": "events", "session": session, "since": "ev4"})); poll["refresh"] != false || poll["contacts_changed"] != true {
		t.Errorf("a refresh for contacts alone must not refresh mail: %v", poll)
	}
}

func TestContactsSyncReportsNoDeletionItWasNotTold(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	book := newAddressBook(f)
	book.log = append(book.log, map[string]any{"Contacts": []any{map[string]any{"ID": "c1"}}})
	reply := call(t, map[string]any{"op": "contacts_sync", "session": session, "since": "ev0"})
	if reply["error"] == nil || reply["result"] != nil {
		t.Fatalf("a change without an action: reply = %v", reply)
	}
	for _, refused := range []struct {
		status int
		code   proton.Code
		gone   bool
	}{{404, 0, true}, {422, 2501, true}, {422, 2001, false}, {500, 2501, false}} {
		if got := notFound(&proton.APIError{Status: refused.status, Code: refused.code}); got != refused.gone {
			t.Errorf("%d with code %d: gone = %v", refused.status, refused.code, got)
		}
	}
}

func TestContactsSyncStopsAtEnoughChanges(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	book := newAddressBook(f)
	for step := range 5 {
		var items []any
		for i := range 40 {
			items = append(items, map[string]any{"ID": fmt.Sprintf("d%d-%d", step, i), "Action": 0})
		}
		book.log = append(book.log, map[string]any{"Contacts": items})
	}
	reply := syncContacts(t, session, map[string]any{"since": "ev0"})
	changes := reply["changes"].(map[string]any)
	if changes["more"] != true || reply["event_id"] != "ev3" || len(changes["deleted"].([]any)) != 120 {
		t.Fatalf("reply = %v", reply)
	}
	reply = syncContacts(t, session, map[string]any{"since": reply["event_id"]})
	if changes := reply["changes"].(map[string]any); changes["more"] != false || len(changes["deleted"].([]any)) != 80 {
		t.Fatalf("reply = %v", reply)
	}
}

func saveContact(t *testing.T, session map[string]any, id any, vcard string) map[string]any {
	t.Helper()
	request := map[string]any{"op": "contact_save", "session": session, "vcard": vcard}
	if id != nil {
		request["id"] = id
	}
	return call(t, request)
}

func TestContactSaveSplitsTheCardsAsProtonsClientsDo(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	text := card("PRODID:-//Example//EN", "UID:u1", "FN:Ada Example", "N:Example;Ada;;;", "EMAIL:ada@example.org",
		"TEL:+41 00 000 00 00", "CATEGORIES:Friends", "X-SOCIALPROFILE:ada", "NOTE:"+strings.Repeat("long note ", 30), "TITLE:")
	saved := result(t, saveContact(t, session, nil, text))["contact"].(map[string]any)
	if saved["id"] != "created0" || saved["signature"] != "verified" || saved["uid"] != "u1" {
		t.Fatalf("saved = %v", saved)
	}
	cards := map[proton.CardType]*proton.Card{}
	for _, card := range book.contacts[0].Cards {
		cards[card.Type] = card
	}
	if len(cards) != 3 {
		t.Fatalf("cards = %v", cards)
	}
	// go-proton-api is the reader sendprefs uses: it must accept our cards.
	merged, err := (&proton.Cards{cards[2], cards[3]}).Merge(own)
	if err != nil {
		t.Fatal(err)
	}
	if merged.Value("EMAIL") != "ada@example.org" || strings.TrimSpace(merged.Value("NOTE")) != strings.TrimSpace(strings.Repeat("long note ", 30)) {
		t.Fatalf("merged = %v", merged)
	}
	want := card("PRODID:-//Example//EN", "CATEGORIES:Friends")
	if cards[0].Data != want || cards[0].Signature != "" {
		t.Fatalf("clear card = %q", cards[0].Data)
	}
	want = card("UID:u1", "PRODID:-//Example//EN", "FN:Ada Example", "item1.EMAIL:ada@example.org")
	if cards[2].Data != want {
		t.Fatalf("signed card = %q", cards[2].Data)
	}
	for _, secret := range []string{"+41", "Friends", "SOCIAL", "long note"} {
		if strings.Contains(cards[2].Data, secret) || strings.Contains(cards[0].Data, secret) != (secret == "Friends") {
			t.Fatalf("%q is in the wrong card", secret)
		}
	}
	if strings.Contains(saved["vcard"].(string), "TITLE") {
		t.Fatal("an empty property was kept")
	}
	for line := range strings.SplitSeq(saved["vcard"].(string), "\r\n") {
		if len(line) > foldAt || strings.TrimRight(line, " ") != line {
			t.Fatalf("badly folded line %q", line)
		}
	}
}

// A caller that does not know what a pinned key is sends the contact back
// without it; the pin has to survive, and with it what send does.
func TestContactSaveKeepsPinnedKeysAndUnknownFields(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	key, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.GetPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	pin := "KEY;PREF=1:data:application/pgp-keys;base64," + base64.StdEncoding.EncodeToString(public)
	settings := func(group string) []string {
		return []string{group + "." + pin, group + ".X-PM-ENCRYPT:true", group + ".X-PM-SIGN:true", group + ".X-PM-SCHEME:pgp-mime"}
	}
	stored := append([]string{"UID:u1", "FN:Frank", "item1.EMAIL;PREF=1:Frank@Example.org"}, settings("item1")...)
	stored = append(stored, "item2.EMAIL;PREF=2:old@example.org")
	stored = append(stored, settings("item2")...)
	book.add("frank", signedCard(t, own, card(stored...)),
		sealedCard(t, own, card("TEL:+41 00 000 00 00", "X-CUSTOM;X=Y:kept", "item5.URL:https://example.org", "item5.X-ABLABEL:Site", "NOTE:old")))

	// Another name, a new address in the group the pinned one had, one
	// address and the telephone number gone.
	saved := result(t, saveContact(t, session, "frank", card("UID:u1", "FN:Franklin",
		"item1.EMAIL:new@example.org", "item2.EMAIL:frank@example.org", "NOTE:new")))["contact"].(map[string]any)
	vcard := saved["vcard"].(string)
	lines, _, err := parseVCard(vcard)
	if err != nil {
		t.Fatal(err)
	}
	groupOf := map[string]string{}
	for _, line := range lines {
		if line.name == "EMAIL" {
			groupOf[line.value] = line.group
		}
	}
	if groupOf["frank@example.org"] != "item1" || groupOf["new@example.org"] == "item1" || groupOf["new@example.org"] == "item2" {
		t.Fatalf("groups = %v in %q", groupOf, vcard)
	}
	for _, line := range lines {
		if isKeySetting(line.name) && line.group != "item1" {
			t.Errorf("%s of a removed address was kept or moved to another address", line.name)
		}
	}
	for text, want := range map[string]int{"KEY;PREF=1:": 1, "X-PM-ENCRYPT:true": 1, "X-PM-SCHEME:pgp-mime": 1, "X-CUSTOM;X=Y:kept": 1, "TEL": 0, "X-ABLABEL": 0, "URL": 0, "NOTE:new": 1, "NOTE": 1} {
		if got := strings.Count(strings.ReplaceAll(vcard, "\r\n ", ""), text); got != want {
			t.Errorf("%q occurs %d times, want %d", text, got, want)
		}
	}
	// What send reads is still there.
	got, err := book.contacts[0].GetSettings(own, "frank@example.org", proton.CardTypeSigned)
	if err != nil || len(got.Keys) != 1 || got.Keys[0].GetFingerprint() != key.GetFingerprint() || got.Encrypt == nil || !*got.Encrypt {
		t.Fatalf("send preferences = %+v, %v", got, err)
	}
	// Sending the contact back as it was handed out changes nothing.
	again := result(t, saveContact(t, session, "frank", vcard))["contact"].(map[string]any)
	if again["vcard"] != vcard {
		t.Fatalf("a round trip changed the contact:\n%q\n%q", vcard, again["vcard"])
	}
	// A setting the caller does send replaces the stored one.
	changed := result(t, saveContact(t, session, "frank", strings.Replace(vcard, "X-PM-ENCRYPT:true", "X-PM-ENCRYPT:false", 1)))["contact"].(map[string]any)
	if text := changed["vcard"].(string); !strings.Contains(text, "X-PM-ENCRYPT:false") || strings.Contains(text, "X-PM-ENCRYPT:true") {
		t.Fatalf("vcard = %q", text)
	}
}

func TestMergeVCard(t *testing.T) {
	parse := func(lines ...string) []contentLine {
		parsed, _, err := parseVCard(card(lines...))
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	cases := []struct {
		name               string
		sent, stored, want []string
	}{
		{"addresses that share a group keep their settings",
			[]string{"FN:A", "EMAIL:a@example.org", "EMAIL:b@example.org"},
			[]string{"UID:u", "g.EMAIL:a@example.org", "g.EMAIL:b@example.org", "g.KEY:k"},
			[]string{"UID:u", "FN:A", "g.EMAIL:a@example.org", "item1.EMAIL:b@example.org", "g.KEY:k", "item1.KEY:k"}},
		{"settings outside any group stay with an address outside any group",
			[]string{"FN:A", "item1.EMAIL:a@example.org"},
			[]string{"UID:u", "EMAIL:a@example.org", "KEY:k"},
			[]string{"UID:u", "FN:A", "EMAIL:a@example.org", "KEY:k"}},
		{"a caller's group that is another address's is renamed whole",
			[]string{"FN:A", "item1.TEL:1", "item1.X-ABLABEL:Work", "EMAIL:a@example.org"},
			[]string{"UID:u", "item1.EMAIL:a@example.org", "item1.X-PM-SIGN:true"},
			[]string{"UID:u", "FN:A", "item2.TEL:1", "item2.X-ABLABEL:Work", "item1.EMAIL:a@example.org", "item1.X-PM-SIGN:true"}},
		{"the name falls back to N, then to the address",
			[]string{"UID:x", "N:Example;Ada;;;"}, nil, []string{"UID:x", "FN:Ada Example", "N:Example;Ada;;;"}},
		{"no name at all",
			[]string{"UID:x", "EMAIL:a@example.org"}, nil, []string{"UID:x", "FN:a@example.org", "item1.EMAIL:a@example.org"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stored []contentLine
			if tc.stored != nil {
				stored = parse(tc.stored...)
			}
			merged, err := mergeVCard(parse(tc.sent...), stored)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(merged))
			for i, line := range merged {
				got[i] = line.String()
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("merged = %q\nwant     %q", got, tc.want)
			}
		})
	}
	if _, err := mergeVCard(parse("UID:other", "FN:A"), parse("UID:u", "FN:A")); err == nil {
		t.Fatal("a vCard of another contact was accepted")
	}
	if _, err := mergeVCard(parse("NOTE:x"), nil); err == nil {
		t.Fatal("a contact without name and address was accepted")
	}
	made, err := mergeVCard(parse("FN:A"), nil)
	if err != nil || len(valueOf(made, "UID")) < 30 {
		t.Fatalf("made = %v, %v", made, err)
	}
}

func TestMergeVCardNamesAContactAfterItsOrganisation(t *testing.T) {
	for org, want := range map[string]string{
		`Foo\;Bar Ltd;Sales`: `Foo\;Bar Ltd`,
		`Acme\; Inc`:         `Acme\; Inc`,
		`Acme;Sales`:         `Acme`,
	} {
		merged, err := mergeVCard([]contentLine{{name: "ORG", value: org}}, nil)
		if got := valueOf(merged, "FN"); err != nil || got != want {
			t.Errorf("FN of ORG %q = %q, %v, want %q", org, got, err, want)
		}
	}
	if _, err := mergeVCard([]contentLine{{name: "ORG", value: ";Sales"}}, nil); !errors.Is(err, errNoIdentity) {
		t.Errorf("ORG with an empty name: err = %v, want errNoIdentity", err)
	}
}

func TestContactSaveRefusesWhatItCannotVouchFor(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	stranger := newRing(t, "mallory@example.org")
	book := newAddressBook(f)
	head := card("UID:u1", "FN:Ada")
	book.add("forged", signedCard(t, stranger, head))
	book.add("mixed", signedCard(t, own, head), &proton.Card{Type: proton.CardTypeClear, Data: card("item1.KEY:forged")})
	book.add("locked", signedCard(t, own, head), sealedCard(t, stranger, card("TEL:1")))
	book.add("good", signedCard(t, own, head))
	for id, want := range map[string]string{
		"forged": "contact_unverified", "mixed": "contact_unverified", "locked": "decryption_failed", "absent": "contact_not_found",
	} {
		reply := saveContact(t, session, id, head)
		if code := errorCode(t, reply); code != want || reply["error"].(map[string]any)["session"] == nil {
			t.Errorf("%s = %v, want %s with the session", id, reply, want)
		}
	}
	if code := errorCode(t, saveContact(t, session, "good", card("UID:u2", "FN:Other"))); code != "invalid_contact" {
		t.Errorf("another contact's vCard = %s", code)
	}
	if n := book.count("PUT /contacts/v4/forged") + book.count("PUT /contacts/v4/mixed") + book.count("PUT /contacts/v4/locked") + book.count("PUT /contacts/v4/good"); n != 0 {
		t.Fatalf("%d refused saves reached the server", n)
	}
	book.createCode = 2500
	if code := errorCode(t, saveContact(t, session, nil, head)); code != "contact_save_failed" {
		t.Errorf("a refused create = %s", code)
	}
}

// A refused contact was not saved; after a transport failure it may have been,
// and the caller has to look for it before creating it again.
func TestContactSaveClassifiesAFailedRequest(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	head := card("UID:u1", "FN:Ada")
	book.add("good", signedCard(t, own, head))
	var method, path string
	var status int
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.Method == method && r.URL.Path == path {
			writeJSON(w, status, map[string]any{"Code": 2500, "Error": "secret detail"})
			return true
		}
		return book.serve(w, r)
	})
	for name, tc := range map[string]struct {
		id           any
		method, path string
		status       int
		want         string
	}{
		"refused create":      {nil, http.MethodPost, "/contacts/v4", http.StatusUnprocessableEntity, "contact_save_failed"},
		"create server error": {nil, http.MethodPost, "/contacts/v4", http.StatusInternalServerError, "transport_failed"},
		"refused update":      {"good", http.MethodPut, "/contacts/v4/good", http.StatusUnprocessableEntity, "contact_save_failed"},
		"update server error": {"good", http.MethodPut, "/contacts/v4/good", http.StatusInternalServerError, "transport_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			method, path, status = tc.method, tc.path, tc.status
			reply := saveContact(t, session, tc.id, head)
			if code := errorCode(t, reply); code != tc.want || reply["error"].(map[string]any)["session"] == nil {
				t.Fatalf("reply = %v, want %s with the session", reply, tc.want)
			}
			if raw, _ := json.Marshal(reply); strings.Contains(string(raw), "secret detail") {
				t.Fatalf("server text leaked: %s", raw)
			}
		})
	}
}

func TestContactDeleteReportsEachID(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	for _, id := range []string{"a", "b", "c"} {
		book.add(id, signedCard(t, own, card("FN:"+id)))
	}
	book.refused = []string{"b"}
	outcomes := result(t, call(t, map[string]any{"op": "contact_delete", "session": session, "ids": []string{"a", "b", "c"}}))["outcomes"].([]any)
	codes := map[string]any{}
	for _, row := range outcomes {
		codes[row.(map[string]any)["id"].(string)] = row.(map[string]any)["code"]
	}
	if codes["a"] != nil || codes["b"] != "request_failed" || codes["c"] != nil || len(book.contacts) != 1 {
		t.Fatalf("outcomes = %v, left = %v", codes, book.contacts)
	}
}

// Only the server's answer for an id says that it is gone: a reply without one
// fails the call.
func TestContactDeleteNeedsAnAnswerForEveryID(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	done := map[string]any{"Code": 1000}
	var answer any
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.URL.Path != "/contacts/v4/delete" {
			return false
		}
		writeJSON(w, 200, map[string]any{"Code": 1001, "Responses": answer})
		return true
	})
	for name, responses := range map[string]any{
		"none":         nil,
		"empty":        []any{},
		"one left out": []any{map[string]any{"ID": "a", "Response": done}},
		"another id":   []any{map[string]any{"ID": "a", "Response": done}, map[string]any{"ID": "x", "Response": done}},
		"no code":      []any{map[string]any{"ID": "a", "Response": done}, map[string]any{"ID": "b"}},
		"not a list":   "server text",
	} {
		answer = responses
		reply := call(t, map[string]any{"op": "contact_delete", "session": session, "ids": []string{"a", "b"}})
		if reply["error"] == nil || errorCode(t, reply) != "request_failed" || reply["error"].(map[string]any)["session"] == nil {
			t.Errorf("%s = %v, want request_failed with the session", name, reply)
		}
	}
}

// A fold may fall anywhere in a line, in a property's name too.
func TestContactSaveReadsFoldedPropertyNames(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	book.add("folded", signedCard(t, own, card("UID;X-A=b\r\n :old", "FN:A")))
	saved := result(t, saveContact(t, session, "folded", card("FN:B", "VERSION\r\n X:1")))["contact"].(map[string]any)
	vcard := saved["vcard"].(string)
	if saved["uid"] != "old" || strings.Count(vcard, "UID") != 1 || !strings.Contains(vcard, "VERSION\r\n X:1\r\n") {
		t.Fatalf("saved = %v", saved)
	}
}

// A token rotated while contacts are read must come back, on success and on
// failure alike.
func TestContactOperationsReturnTheRotatedSession(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	own := f.account("alice").userKR
	book := newAddressBook(f)
	book.add("good", signedCard(t, own, card("UID:u", "FN:A")))
	expired := false
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if strings.HasPrefix(r.URL.Path, "/contacts/v4") && !expired {
			expired = true
			writeJSON(w, http.StatusUnauthorized, map[string]any{"Code": 401})
			return true
		}
		return book.serve(w, r)
	})
	reply := syncContacts(t, session, nil)
	rotated := reply["session"].(map[string]any)
	if rotated["refresh_token"] == session["refresh_token"] || len(reply["contacts"].([]any)) != 1 {
		t.Fatalf("the rotated session is lost: %v", reply)
	}
	expired = false
	failed := saveContact(t, rotated, "absent", card("FN:A"))["error"].(map[string]any)
	if failed["code"] != "contact_not_found" || failed["session"].(map[string]any)["refresh_token"] == rotated["refresh_token"] {
		t.Fatalf("the rotated session is lost: %v", failed)
	}
}

func TestContactRequestsAreCheckedBeforeAnyNetwork(t *testing.T) {
	session := `"session":{"login":"a","user_id":"u","uid":"x","access_token":"t","refresh_token":"r","key_pass":""}`
	good := `"BEGIN:VCARD\nVERSION:4.0\nFN:A\nEND:VCARD"`
	for raw, want := range map[string]string{
		`{"version":1,"op":"contacts_sync"}`:                                                                "session_invalid",
		`{"version":1,"op":"contacts_sync",` + session + `,"since":"../x"}`:                                 "invalid_id",
		`{"version":1,"op":"contacts_sync",` + session + `,"cursor":"x"}`:                                   "invalid_page",
		`{"version":1,"op":"contacts_sync",` + session + `,"cursor":"0-1"}`:                                 "invalid_page",
		`{"version":1,"op":"contacts_sync",` + session + `,"cursor":"1-01"}`:                                "invalid_page",
		`{"version":1,"op":"contacts_sync",` + session + `,"cursor":"1-1","since":"a"}`:                     "invalid_request",
		`{"version":1,"op":"contacts_sync",` + session + `,"limit":1}`:                                      "invalid_request",
		`{"version":1,"op":"contact_save",` + session + `}`:                                                 "invalid_request",
		`{"version":1,"op":"contact_save","vcard":` + good + `}`:                                            "session_invalid",
		`{"version":1,"op":"contact_save",` + session + `,"id":"a/b","vcard":` + good + `}`:                 "invalid_id",
		`{"version":1,"op":"contact_save",` + session + `,"vcard":"FN:A"}`:                                  "invalid_contact",
		`{"version":1,"op":"contact_save",` + session + `,"vcard":"BEGIN:VCARD\nFN:A\nbad\nEND:VCARD"}`:     "invalid_contact",
		`{"version":1,"op":"contact_save",` + session + `,"vcard":"BEGIN:VCARD\nNOTE:x\nEND:VCARD"}`:        "invalid_contact",
		`{"version":1,"op":"contact_save",` + session + `,"vcard":"` + strings.Repeat("x", 1<<20+1) + `"}`:  "contact_too_large",
		`{"version":1,"op":"contact_delete",` + session + `}`:                                               "invalid_request",
		`{"version":1,"op":"contact_delete",` + session + `,"ids":["a/b"]}`:                                 "invalid_id",
		`{"version":1,"op":"contact_delete",` + session + `,"ids":[` + strings.Repeat(`"a",`, 50) + `"a"]}`: "invalid_batch",
	} {
		if got := codeOf(t, raw); got != want {
			t.Errorf("%.120s = %q, want %q", raw, got, want)
		}
	}
}
