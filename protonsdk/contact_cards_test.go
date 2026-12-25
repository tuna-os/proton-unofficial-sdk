package protonsdk

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-vcard"
)

// card builds a contact card of the given type holding the property pairs,
// encrypted and signed with the account's user key as the type says.
func (a account) card(t *testing.T, cardType proton.CardType, pairs ...string) *proton.Card {
	t.Helper()
	card, err := proton.NewCard(a.userKR, cardType)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(pairs); i += 2 {
		if err := card.Add(a.userKR, pairs[i], &vcard.Field{Value: pairs[i+1]}); err != nil {
			t.Fatal(err)
		}
	}
	return card
}

// syncOne lists an address book of the one contact c.
func syncOne(t *testing.T, cards func(account) []*proton.Card) map[string]any {
	t.Helper()
	f := newFixture(t)
	f.user("alice")
	newAddressBook(f).add("c", cards(f.account("alice"))...)
	row := rowsByID(t, syncContacts(t, loginAs(t, "alice"), nil)["contacts"])["c"]
	if row == nil {
		t.Fatal("the contact is hidden")
	}
	return row
}

func TestContactsSyncDecryptsAndVerifiesCards(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	book := newAddressBook(f)
	signed := func(name string) *proton.Card {
		return alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, name, vcard.FieldEmail, "ada@example.com")
	}
	both := proton.CardTypeEncrypted | proton.CardTypeSigned
	book.add("whole", signed("Ada"),
		alice.card(t, both, vcard.FieldNote, "secret note"),
		alice.card(t, proton.CardTypeClear, vcard.FieldCategories, "Friends"))
	book.add("plain", signed("Bob"))
	forged := signed("Mallory")
	forged.Data = strings.Replace(forged.Data, "ada@", "eve@", 1)
	book.add("tampered", forged, alice.card(t, both, vcard.FieldNote, "do not show"))
	garbled := alice.card(t, both, vcard.FieldNote, "x")
	garbled.Data = "not a PGP message"
	book.add("unopened", signed("Carol"), garbled)

	got := syncContacts(t, loginAs(t, "alice"), nil)
	rows := rowsByID(t, got["contacts"])
	if got["session"] == nil || got["total"] != float64(4) || got["next_cursor"] != nil || len(rows) != 4 {
		t.Fatalf("contacts_sync = %v", got)
	}

	row := rows["whole"]
	text := row["vcard"].(string)
	for _, line := range []string{"BEGIN:VCARD\r\n", "FN:Ada\r\n", "EMAIL:ada@example.com\r\n", "NOTE:secret note\r\n", "END:VCARD\r\n"} {
		if !strings.Contains(text, line) {
			t.Errorf("vcard lacks %q: %q", line, text)
		}
	}
	// What nobody signed can be told from the rest, line by line.
	unverified, _ := row["unverified_vcard"].(string)
	if !strings.Contains(unverified, "CATEGORIES:Friends\r\n") {
		t.Errorf("unverified_vcard = %q", unverified)
	}
	for _, signed := range []string{"Ada", "ada@", "secret note"} {
		if strings.Contains(unverified, signed) {
			t.Errorf("signed data in unverified_vcard: %q", unverified)
		}
	}
	if !slices.Equal(stringsOf(t, row["unsigned_fields"]), []string{"CATEGORIES"}) {
		t.Errorf("unsigned_fields = %v", row["unsigned_fields"])
	}
	if row := rows["plain"]; row["unverified_vcard"] != nil || row["signature"] != "verified" || row["code"] != nil {
		t.Errorf("a fully signed contact has unverified data: %v", row)
	}

	// Neither of these may pass for a good contact, or be missed.
	row = rows["tampered"]
	if row["signature"] != "invalid" || !strings.Contains(row["unverified_vcard"].(string), "eve@example.com") ||
		strings.Contains(row["unverified_vcard"].(string), "do not show") {
		t.Errorf("tampered = %v", row)
	}
	row = rows["unopened"]
	if row["code"] != "decryption_failed" || row["unverified_vcard"] != nil || !strings.Contains(row["vcard"].(string), "FN:Carol\r\n") {
		t.Errorf("unopened = %v", row)
	}
}

func TestContactsSyncPages(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	book := newAddressBook(f)
	one := alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "a")
	var want []string
	for i := range contactExportPage*maxExportRounds + 1 {
		want = append(want, fmt.Sprintf("c%d", i))
		book.add(want[i], one)
	}
	session := loginAs(t, "alice")

	var found []string
	extra := map[string]any{}
	calls := 0
	for calls < 4 {
		got := syncContacts(t, session, extra)
		found = append(found, ids(got["contacts"].([]any))...)
		calls++
		if got["next_cursor"] == nil {
			break
		}
		extra["cursor"] = got["next_cursor"]
	}
	slices.Sort(found)
	slices.Sort(want)
	if calls != 2 || !slices.Equal(found, want) {
		t.Fatalf("%d calls found %v, want %v", calls, found, want)
	}
	past := syncContacts(t, session, map[string]any{"cursor": fmt.Sprintf("9-%d", len(want))})
	if len(past["contacts"].([]any)) != 0 || past["next_cursor"] != nil || past["total"] != float64(len(want)) {
		t.Fatalf("page past the end = %v", past)
	}
}

func TestContactsSyncOfAnEmptyAddressBook(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if !strings.HasPrefix(r.URL.Path, "/contacts/v4") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Code":1000,"Contacts":[],"Total":0}`)
		return true
	})
	got := syncContacts(t, session, nil)
	if len(got["contacts"].([]any)) != 0 || len(got["all_ids"].([]any)) != 0 || got["total"] != float64(0) ||
		got["next_cursor"] != nil || got["session"] == nil {
		t.Fatalf("contacts_sync = %v", got)
	}
}

func TestContactsSyncHandsBackARotatedSession(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	newAddressBook(f).add("a", alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "a"))
	f.srv.SetAuthLife(time.Second)
	session := loginAs(t, "alice")
	time.Sleep(1500 * time.Millisecond)

	got := syncContacts(t, session, nil)
	rotated := got["session"].(map[string]any)
	if rotated["refresh_token"] == session["refresh_token"] {
		t.Fatal("the reply still carries the pre-refresh token")
	}

	// A failure after a rotation hands the new session back too.
	time.Sleep(1500 * time.Millisecond)
	f.failOn(func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/contacts/v4/") },
		http.StatusUnprocessableEntity, `{"Code":2061,"Error":"server text"}`)
	reply := call(t, map[string]any{"op": "contacts_sync", "session": rotated})
	if code := errorCode(t, reply); code != "request_failed" {
		t.Fatalf("code = %q", code)
	}
	again := reply["error"].(map[string]any)["session"].(map[string]any)
	if again["refresh_token"] == rotated["refresh_token"] {
		t.Fatal("the error reply dropped the rotated session")
	}
}

func TestContactsSyncRefusesBadRequests(t *testing.T) {
	session := `"session":{"login":"a","user_id":"u","uid":"i","access_token":"a","refresh_token":"r"}`
	for name, tc := range map[string]struct{ request, code string }{
		"no session":       {`{"version":1,"op":"contacts_sync"}`, "session_invalid"},
		"unknown field":    {`{"version":1,"op":"contacts_sync","limit":1,` + session + `}`, "invalid_request"},
		"empty cursor":     {`{"version":1,"op":"contacts_sync","cursor":"",` + session + `}`, "invalid_page"},
		"first page":       {`{"version":1,"op":"contacts_sync","cursor":"0-1",` + session + `}`, "invalid_page"},
		"negative page":    {`{"version":1,"op":"contacts_sync","cursor":"-1-1",` + session + `}`, "invalid_page"},
		"huge page":        {`{"version":1,"op":"contacts_sync","cursor":"1000001-1",` + session + `}`, "invalid_page"},
		"negative total":   {`{"version":1,"op":"contacts_sync","cursor":"1--1",` + session + `}`, "invalid_page"},
		"cursor no string": {`{"version":1,"op":"contacts_sync","cursor":1,` + session + `}`, "invalid_request"},
	} {
		if reply := Request(tc.request); !strings.Contains(reply, `"code":"`+tc.code+`"`) {
			t.Errorf("%s: reply = %s", name, reply)
		}
	}
}

// rawCard builds a card that stores text as it is. The signature, if the type
// has one, covers signedText.
func (a account) rawCard(t *testing.T, cardType proton.CardType, text, signedText string) *proton.Card {
	t.Helper()
	card := &proton.Card{Type: cardType, Data: text}
	if cardType&proton.CardTypeSigned != 0 {
		sig, err := a.userKR.SignDetached(crypto.NewPlainMessageFromString(signedText))
		if err != nil {
			t.Fatal(err)
		}
		if card.Signature, err = sig.GetArmored(); err != nil {
			t.Fatal(err)
		}
	}
	if cardType&proton.CardTypeEncrypted != 0 {
		enc, err := a.userKR.Encrypt(crypto.NewPlainMessageFromString(text), nil)
		if err != nil {
			t.Fatal(err)
		}
		if card.Data, err = enc.GetArmored(); err != nil {
			t.Fatal(err)
		}
	}
	return card
}

// Proton's web client signs a signed-only card without the spaces and tabs
// that end its lines, and stores it with them.
func TestContactsSyncVerifiesCardsSignedWithoutTrailingSpaces(t *testing.T) {
	for name, tc := range map[string]struct{ stored, signed string }{
		"value ending in a space": {card("FN:Ada "), card("FN:Ada")},
		"value ending in a tab":   {card("FN:Ada\t"), card("FN:Ada")},
		"fold after a space":      {card("FN:Ada ", " Lovelace"), card("FN:Ada", " Lovelace")},
		"bare line feeds": {
			strings.ReplaceAll(card("FN:Ada "), "\r\n", "\n"),
			strings.ReplaceAll(card("FN:Ada"), "\r\n", "\n"),
		},
		// Other clients sign the text as they store it.
		"signed as stored": {card("FN:Ada "), card("FN:Ada ")},
	} {
		t.Run(name, func(t *testing.T) {
			row := syncOne(t, func(a account) []*proton.Card {
				return []*proton.Card{a.rawCard(t, proton.CardTypeSigned, tc.stored, tc.signed)}
			})
			if row["signature"] != "verified" || row["code"] != nil || row["unverified_vcard"] != nil {
				t.Fatalf("row = %v", row)
			}
			want := strings.ReplaceAll(strings.ReplaceAll(tc.stored, "\r\n", "\n"), "\n", "\r\n")
			if row["vcard"] != want {
				t.Fatalf("vcard = %q, want %q", row["vcard"], want)
			}
		})
	}
}

// The properties come back as the cards hold them, not as a parser would
// write them again.
func TestContactsSyncKeepsPropertyLinesVerbatim(t *testing.T) {
	lines := []string{
		`ADR;LABEL="1 Main St; Town: X":;;1 Main St;Town;;;`,
		`ADR;LABEL="1 Main St, Town":;;1 Main St;Town;;;`,
		`EMAIL;X-A="a:b":a@b.c`,
		`N;SORT-AS="Harten","Rene":van der Harten;Rene;;;`,
		`ORG:Acme\; Inc`,
		`CATEGORIES:Friends,Work`,
		`NOTE:one\Ntwo, three`,
		`item1.TEL;HOME:123`,
		`X-LONG:folded`,
		`  line`,
	}
	both := proton.CardTypeEncrypted | proton.CardTypeSigned
	for name, cardType := range map[string]proton.CardType{
		"clear": proton.CardTypeClear, "signed": proton.CardTypeSigned,
		"encrypted": proton.CardTypeEncrypted, "encrypted and signed": both,
	} {
		t.Run(name, func(t *testing.T) {
			text := card(lines...)
			row := syncOne(t, func(a account) []*proton.Card {
				return []*proton.Card{a.rawCard(t, cardType, text, text)}
			})
			if row["vcard"] != text {
				t.Fatalf("vcard = %q, want %q", row["vcard"], text)
			}
			want := any(text)
			if cardType&proton.CardTypeSigned != 0 {
				want = nil
			}
			if row["unverified_vcard"] != want {
				t.Fatalf("unverified_vcard = %q, want %q", row["unverified_vcard"], want)
			}
		})
	}
}

func TestContactsSyncMergesCardsIntoOneVCard(t *testing.T) {
	first := "begin:vcard\r\nVERSION:4.0\r\nFN:Ada\r\nend:vcard"
	second := card("NOTE:n") + "\r\n"
	row := syncOne(t, func(a account) []*proton.Card {
		return []*proton.Card{
			a.rawCard(t, proton.CardTypeSigned, first, first),
			a.rawCard(t, proton.CardTypeSigned, second, second),
		}
	})
	if row["vcard"] != card("FN:Ada", "NOTE:n") {
		t.Fatalf("vcard = %q", row["vcard"])
	}
}

// A card that is not exactly one vCard is not passed on in part.
func TestContactsSyncReportsABrokenVCardAsUnreadable(t *testing.T) {
	for name, text := range map[string]string{
		"no begin":      "FN:Ada\r\nEND:VCARD\r\n",
		"no end":        "BEGIN:VCARD\r\nFN:Ada\r\n",
		"two cards":     card("FN:Ada") + card("FN:Eve"),
		"nested begin":  card("BEGIN:VCARD", "FN:Ada"),
		"text past end": card("FN:Ada") + "NOTE:x\r\n",
		"empty":         "",
		"bare begin":    card("BEGIN", "FN:Ada"),
		"parameters":    "BEGIN;X=1:VCARD\r\nFN:Ada\r\nEND:VCARD\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			row := syncOne(t, func(a account) []*proton.Card {
				return []*proton.Card{a.rawCard(t, proton.CardTypeClear, text, "")}
			})
			if row["code"] != "content_invalid" || row["signature"] != "missing" || row["vcard"] != "BEGIN:VCARD\r\nVERSION:4.0\r\nEND:VCARD\r\n" {
				t.Fatalf("row = %v", row)
			}
		})
	}
}

// A save writes the lines it does not change as they were stored: quoted
// parameters, folds, escapes and the case of names included, and also a line
// that is not a property at all.
func TestContactSaveLeavesUntouchedLinesAlone(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	book := newAddressBook(f)
	signed := card("UID:u", "FN:Ada", `item1.email;X-A="a:b";PREF=1:ada@example.org`,
		"item1.KEY;PREF=1:data:application/pgp-keys;ba", " se64,AAAA", `item1.X-PM-LABEL;X="open:x`)
	private := []string{
		`ADR;LABEL="1 Main St; Town: X":;;1 Main St;Town;;;`,
		`N;SORT-AS="Harten","Rene":van der Harten;Rene;;;`,
		`ORG:Acme\; Inc`,
		`NOTE:one\Ntwo, three\, four`,
		"X-FOLDED:fol", " ded", "\t twice",
		"X-LONG:" + strings.Repeat("0123456789", 12),
		"no property at all",
	}
	spaced := []string{"X-SPACES:a ", " b", "TITLE:ends in space "}
	book.add("c", alice.rawCard(t, proton.CardTypeSigned, signed, signed),
		alice.rawCard(t, proton.CardTypeEncrypted|proton.CardTypeSigned, card(append(private, spaced...)...), card(append(private, spaced...)...)))
	session := loginAs(t, "alice")
	before := rowsByID(t, syncContacts(t, session, nil)["contacts"])["c"]["vcard"].(string)
	if !strings.Contains(before, strings.Join(append(private, spaced...), "\r\n")) {
		t.Fatalf("vcard = %q", before)
	}

	reply := saveContact(t, session, "c", strings.Replace(before, "FN:Ada", "FN:Ada L", 1))
	saved := result(t, reply)["contact"].(map[string]any)
	after := saved["vcard"].(string)
	for _, line := range append(strings.Split(strings.TrimSuffix(strings.Split(signed, "FN:Ada\r\n")[1], "\r\nEND:VCARD\r\n"), "\r\n"), private...) {
		if !strings.Contains(after, "\r\n"+line+"\r\n") {
			t.Errorf("%q was changed: %q", line, after)
		}
	}
	// White space at the end of a line would not survive every reader's
	// signature check. Inside a value it is kept.
	if !strings.Contains(after, "X-SPACES:a b\r\n") || !strings.Contains(after, "TITLE:ends in space\r\n") || saved["signature"] != "verified" {
		t.Errorf("saved = %v", saved)
	}
	stored := book.contacts[0].Cards
	at := slices.IndexFunc(stored, func(card *proton.Card) bool { return card.Type == proton.CardTypeSigned })
	if !strings.Contains(stored[at].Data, `item1.X-PM-LABEL;X="open:x`) {
		t.Errorf("a setting that cannot be read left its card: %q", stored[at].Data)
	}

	// A line that is no property is taken only when it was there before.
	if code := errorCode(t, saveContact(t, session, "c", strings.Replace(after, "no property at all", "another one", 1))); code != "invalid_contact" {
		t.Errorf("code = %q", code)
	}
	// A client that drops it does not delete it.
	reply = saveContact(t, session, "c", strings.Replace(after, "no property at all\r\n", "", 1))
	if text := result(t, reply)["contact"].(map[string]any)["vcard"].(string); !strings.Contains(text, "no property at all\r\n") {
		t.Errorf("vcard = %q", text)
	}
}
