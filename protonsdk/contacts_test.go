package protonsdk

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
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

// contact stores a contact holding the given cards. The test server makes a
// contact out of one card, which must name it, and checks it against the
// address key; the real cards, signed with the user key as Proton's clients
// sign them, replace it by update.
func (a account) contact(t *testing.T, name string, cards ...*proton.Card) string {
	t.Helper()
	ctx := context.Background()
	byAddress := a
	byAddress.userKR = a.addrKR
	first := byAddress.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, name)
	created, err := a.client.CreateContacts(ctx, proton.CreateContactsReq{
		Contacts: []proton.ContactCards{{Cards: proton.Cards{first}}},
	})
	if err != nil || len(created) != 1 || created[0].Response.Code != proton.SuccessCode {
		t.Fatalf("create contact: %v %+v", err, created)
	}
	id := created[0].Response.Contact.ID
	if _, err := a.client.UpdateContact(ctx, id, proton.UpdateContactReq{Cards: cards}); err != nil {
		t.Fatal(err)
	}
	return id
}

func contactRow(t *testing.T, got map[string]any, id string) map[string]any {
	t.Helper()
	for _, row := range got["contacts"].([]any) {
		if row := row.(map[string]any); row["id"] == id {
			return row
		}
	}
	t.Fatalf("contact %s is not in %v", id, got["contacts"])
	return nil
}

func TestContactsSyncDecryptsAndVerifiesCards(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	signed := func(name string) *proton.Card {
		return alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, name, vcard.FieldEmail, "ada@example.com")
	}
	both := proton.CardTypeEncrypted | proton.CardTypeSigned
	whole := alice.contact(t, "Ada", signed("Ada"),
		alice.card(t, both, vcard.FieldNote, "secret note"),
		alice.card(t, proton.CardTypeClear, vcard.FieldCategories, "Friends"))
	plain := alice.contact(t, "Bob", signed("Bob"))
	forged := signed("Mallory")
	forged.Data = strings.Replace(forged.Data, "ada@", "eve@", 1)
	tampered := alice.contact(t, "Mallory", forged, alice.card(t, both, vcard.FieldNote, "do not show"))
	garbled := alice.card(t, both, vcard.FieldNote, "x")
	garbled.Data = "not a PGP message"
	unopened := alice.contact(t, "Carol", signed("Carol"), garbled)

	reply := call(t, map[string]any{"op": "contacts_sync", "session": loginAs(t, "alice"), "limit": 50})
	got := result(t, reply)
	if got["session"] == nil || got["total"] != float64(4) || got["next_page"] != nil {
		t.Fatalf("contacts_sync = %v", got)
	}
	unreadable := stringsOf(t, got["unreadable"])
	want := []string{tampered, unopened}
	slices.Sort(unreadable)
	slices.Sort(want)
	if !slices.Equal(unreadable, want) || len(got["contacts"].([]any)) != 2 {
		t.Fatalf("unreadable = %v, contacts = %v", unreadable, got["contacts"])
	}

	row := contactRow(t, got, whole)
	verified := row["vcard"].(string)
	for _, line := range []string{"BEGIN:VCARD\r\n", "FN:Ada\r\n", "EMAIL:ada@example.com\r\n", "NOTE:secret note\r\n", "END:VCARD\r\n"} {
		if !strings.Contains(verified, line) {
			t.Errorf("vcard lacks %q: %q", line, verified)
		}
	}
	if strings.Contains(verified, "Friends") {
		t.Errorf("unsigned data in the verified vcard: %q", verified)
	}
	if unverified, _ := row["unverified_vcard"].(string); !strings.Contains(unverified, "CATEGORIES:Friends\r\n") {
		t.Errorf("unverified_vcard = %q", unverified)
	}
	if row := contactRow(t, got, plain); row["unverified_vcard"] != nil {
		t.Errorf("a fully signed contact has unverified data: %v", row)
	}
}

func TestContactsSyncPages(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	var want []string
	for _, name := range []string{"a", "b", "c"} {
		want = append(want, alice.contact(t, name, alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, name)))
	}
	session := loginAs(t, "alice")

	var found []string
	page := any(float64(0))
	calls := 0
	for page != nil && calls < 4 {
		got := result(t, call(t, map[string]any{"op": "contacts_sync", "session": session, "limit": 2, "page": page}))
		found = append(found, ids(got["contacts"].([]any))...)
		page = got["next_page"]
		calls++
	}
	slices.Sort(found)
	slices.Sort(want)
	if calls != 2 || !slices.Equal(found, want) {
		t.Fatalf("%d calls found %v, want %v", calls, found, want)
	}
	past := result(t, call(t, map[string]any{"op": "contacts_sync", "session": session, "limit": 2, "page": 9}))
	if len(past["contacts"].([]any)) != 0 || past["next_page"] != nil || past["total"] != float64(3) {
		t.Fatalf("page past the end = %v", past)
	}
}

func TestContactsSyncOfAnEmptyAddressBook(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	// The test server cannot page an empty address book; Proton answers
	// with an empty list.
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.URL.Path != "/contacts/v4" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Code":1000,"Contacts":[],"Total":0}`)
		return true
	})
	got := result(t, call(t, map[string]any{"op": "contacts_sync", "session": session, "limit": 50}))
	if len(got["contacts"].([]any)) != 0 || len(got["unreadable"].([]any)) != 0 || got["total"] != float64(0) ||
		got["next_page"] != nil || got["session"] == nil {
		t.Fatalf("contacts_sync = %v", got)
	}
}

func TestContactsSyncHandsBackARotatedSession(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	alice.contact(t, "a", alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "a"))
	f.srv.SetAuthLife(time.Second)
	session := loginAs(t, "alice")
	time.Sleep(1500 * time.Millisecond)

	got := result(t, call(t, map[string]any{"op": "contacts_sync", "session": session, "limit": 50}))
	rotated := got["session"].(map[string]any)
	if rotated["refresh_token"] == session["refresh_token"] {
		t.Fatal("the reply still carries the pre-refresh token")
	}

	// A failure after a rotation hands the new session back too.
	time.Sleep(1500 * time.Millisecond)
	f.failOn(func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/contacts/v4/") },
		http.StatusUnprocessableEntity, `{"Code":2061,"Error":"server text"}`)
	reply := call(t, map[string]any{"op": "contacts_sync", "session": rotated, "limit": 50})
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
		"no session":    {`{"version":1,"op":"contacts_sync","limit":1}`, "session_invalid"},
		"no limit":      {`{"version":1,"op":"contacts_sync",` + session + `}`, "invalid_request"},
		"zero limit":    {`{"version":1,"op":"contacts_sync","limit":0,` + session + `}`, "invalid_page"},
		"large limit":   {`{"version":1,"op":"contacts_sync","limit":51,` + session + `}`, "invalid_page"},
		"negative page": {`{"version":1,"op":"contacts_sync","limit":1,"page":-1,` + session + `}`, "invalid_page"},
		"huge page":     {`{"version":1,"op":"contacts_sync","limit":1,"page":1000001,` + session + `}`, "invalid_page"},
	} {
		if reply := Request(tc.request); !strings.Contains(reply, `"code":"`+tc.code+`"`) {
			t.Errorf("%s: reply = %s", name, reply)
		}
	}
}
