package protonsdk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-vcard"
)

// contactServer answers contact creation, which the test server does one
// contact per card. It stores what was sent, so that it can be read back.
type contactServer struct {
	sent []proton.Cards
	puts int
}

func serveContactCreate(t *testing.T, f *fixture, alice account) *contactServer {
	t.Helper()
	server := &contactServer{}
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.Method == http.MethodPut {
			server.puts++
		}
		if r.Method != http.MethodPost || r.URL.Path != "/contacts/v4" {
			return false
		}
		var request proton.CreateContactsReq
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Contacts) != 1 ||
			request.Overwrite != 0 || request.Labels != 0 {
			t.Errorf("create request = %+v, %v", request, err)
			return false
		}
		server.sent = append(server.sent, request.Contacts[0].Cards)
		id := alice.contact(t, "x", request.Contacts[0].Cards...)
		writeJSON(w, map[string]any{"Code": 1001, "Responses": []any{
			map[string]any{"Index": 0, "Response": map[string]any{"Code": 1000, "Contact": map[string]any{"ID": id}}},
		}})
		return true
	})
	return server
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func contactFixture(t *testing.T) (*fixture, account, map[string]any) {
	t.Helper()
	f := newFixture(t)
	f.user("alice")
	return f, f.account("alice"), loginAs(t, "alice")
}

func saveContact(t *testing.T, session map[string]any, id, text string) map[string]any {
	t.Helper()
	request := map[string]any{"op": "contact_save", "session": session, "vcard": text}
	if id != "" {
		request["id"] = id
	}
	return call(t, request)
}

func TestContactSaveSplitsPropertiesIntoCards(t *testing.T) {
	f, alice, session := contactFixture(t)
	server := serveContactCreate(t, f, alice)
	signed := []string{
		"FN:Ada", "UID:u-1", "item1.EMAIL;PREF=1:ada@example.com", "item1.KEY:data:application/pgp-keys;base64,AAAA",
		"item1.x-pm-mimetype:text/plain", "item1.X-PM-ENCRYPT:true", "item1.X-PM-ENCRYPT-UNTRUSTED:false",
		"item1.X-PM-SIGN:true", "item1.X-PM-SCHEME:pgp-mime", "item1.X-PM-TLS:true", "PRODID:-//x//y",
	}
	clear := []string{"categories:Friends,Work"}
	private := []string{"N:Lovelace;Ada;;;", "item1.TEL:123", "NOTE:secret", "X-PM-OTHER:1"}
	var input []string
	input = append(input, private...)
	input = append(input, clear...)
	input = append(input, signed...)
	got := result(t, saveContact(t, session, "", vcardOf(input...)))
	if got["id"] == "" || got["session"] == nil || len(server.sent) != 1 || len(server.sent[0]) != 3 {
		t.Fatalf("contact_save = %v, sent %v", got, server.sent)
	}

	texts := map[proton.CardType]string{}
	for _, card := range server.sent[0] {
		text := card.Data
		if card.Type&proton.CardTypeEncrypted != 0 {
			message, err := crypto.NewPGPMessageFromArmored(text)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := alice.userKR.Decrypt(message, nil, crypto.GetUnixTime())
			if err != nil {
				t.Fatal(err)
			}
			text = plain.GetString()
		}
		if card.Type&proton.CardTypeSigned != 0 {
			signature, err := crypto.NewPGPSignatureFromArmored(card.Signature)
			if err != nil {
				t.Fatal(err)
			}
			if err := alice.userKR.VerifyDetached(crypto.NewPlainMessageFromString(text), signature, crypto.GetUnixTime()); err != nil {
				t.Fatalf("card type %d: %v", card.Type, err)
			}
		} else if card.Signature != "" {
			t.Errorf("card type %d carries a signature", card.Type)
		}
		texts[card.Type] = strings.ReplaceAll(text, "\r\n", "\n")
	}
	for cardType, lines := range map[proton.CardType][]string{
		proton.CardTypeSigned:                            signed,
		proton.CardTypeClear:                             clear,
		proton.CardTypeEncrypted | proton.CardTypeSigned: private,
	} {
		want := strings.ReplaceAll(vcardOf(lines...), "\r\n", "\n")
		if texts[cardType] != want {
			t.Errorf("card type %d = %q, want %q", cardType, texts[cardType], want)
		}
	}
	row := got["contact"].(map[string]any)
	if row["id"] != got["id"] || row["unverified_vcard"] != vcardOf(clear...) {
		t.Errorf("contact = %v", row)
	}
}

func TestContactSaveLeavesOutEmptyCards(t *testing.T) {
	f, alice, session := contactFixture(t)
	server := serveContactCreate(t, f, alice)
	result(t, saveContact(t, session, "", vcardOf("FN:Ada")))
	if len(server.sent) != 1 || len(server.sent[0]) != 1 || server.sent[0][0].Type != proton.CardTypeSigned {
		t.Fatalf("sent %v", server.sent)
	}
}

func TestContactSaveRoundTrips(t *testing.T) {
	f, alice, session := contactFixture(t)
	serveContactCreate(t, f, alice)
	input := []string{
		`FN:Ada `, "UID:u-1\t",
		`EMAIL;X-A="a:b":a@b.c`,
		// A space that ends a folded line is part of the value.
		`PRODID:one `, ` two`,
		`ADR;LABEL="1 Main St; Town: X":;;1 Main St;Town;;;`,
		`ORG:Acme\; Inc`,
		`NOTE:one\ntwo, three `,
		`X-LONG:folded `, `  line`,
	}
	// Line feeds alone are accepted too.
	saved := result(t, saveContact(t, session, "", strings.ReplaceAll(vcardOf(input...), "\r\n", "\n")))
	got := result(t, call(t, map[string]any{"op": "contacts_sync", "session": session, "ids": []any{saved["id"]}}))
	row := contactRow(t, got, saved["id"].(string))
	signed := vcardOf(`FN:Ada`, `UID:u-1`, `EMAIL;X-A="a:b":a@b.c`, `PRODID:one two`)
	private := []string{
		`ADR;LABEL="1 Main St; Town: X":;;1 Main St;Town;;;`, `ORG:Acme\; Inc`, `NOTE:one\ntwo, three `,
		`X-LONG:folded `, `  line`,
	}
	// Both kinds are signed, so both come back in vcard.
	want := strings.TrimSuffix(signed, "END:VCARD\r\n") + strings.Join(private, "\r\n") + "\r\nEND:VCARD\r\n"
	if row["vcard"] != want || row["unverified_vcard"] != nil {
		t.Fatalf("vcard = %q, want %q", row["vcard"], want)
	}
	if saved["contact"].(map[string]any)["vcard"] != want {
		t.Fatalf("contact = %v", saved["contact"])
	}
}

var generatedUID = regexp.MustCompile(`\r\nUID:urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\r\n`)

func TestContactSaveKeepsOrGeneratesTheUID(t *testing.T) {
	f, alice, session := contactFixture(t)
	serveContactCreate(t, f, alice)
	vcardAfter := func(id, text string) string {
		t.Helper()
		return result(t, saveContact(t, session, id, text))["contact"].(map[string]any)["vcard"].(string)
	}
	first := vcardAfter("", vcardOf("FN:Ada"))
	if !generatedUID.MatchString(first) {
		t.Errorf("no generated UID: %q", first)
	}
	if second := vcardAfter("", vcardOf("FN:Ada", "UID:")); !generatedUID.MatchString(second) ||
		strings.Contains(second, "UID:\r\n") || generatedUID.FindString(second) == generatedUID.FindString(first) {
		t.Errorf("an empty UID was not replaced: %q", second)
	}

	with := alice.contact(t, "a", alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "a", vcard.FieldUID, "old"))
	if got := vcardAfter(with, vcardOf("FN:b")); got != vcardOf("FN:b", "UID:old") {
		t.Errorf("update lost the UID: %q", got)
	}
	if got := vcardAfter(with, vcardOf("FN:b", "UID:new")); got != vcardOf("FN:b", "UID:new") {
		t.Errorf("update ignored the given UID: %q", got)
	}
	without := alice.contact(t, "a", alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "a"))
	if got := vcardAfter(without, vcardOf("FN:b")); !generatedUID.MatchString(got) {
		t.Errorf("no UID on update: %q", got)
	}
	stored, err := alice.client.GetContact(context.Background(), without)
	if err != nil || len(stored.Cards) != 1 || !strings.Contains(stored.Cards[0].Data, "FN:b\r\n") {
		t.Errorf("stored = %+v, %v", stored.Cards, err)
	}
}

func TestContactSaveDoesNotOverwriteWhatItCannotRead(t *testing.T) {
	f, alice, session := contactFixture(t)
	forged := alice.card(t, proton.CardTypeSigned, vcard.FieldFormattedName, "Mallory")
	forged.Data = strings.Replace(forged.Data, "Mallory", "Eve", 1)
	broken := alice.contact(t, "Mallory", forged)
	writes := 0
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/contacts/") {
			writes++
		}
		if r.URL.Path != "/contacts/v4/gone" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"Code":2501,"Error":"server text"}`)
		return true
	})
	for id, want := range map[string]string{"gone": "contact_not_found", broken: "contact_unreadable"} {
		reply := saveContact(t, session, id, vcardOf("FN:Ada"))
		if code := errorCode(t, reply); code != want {
			t.Errorf("code = %q, want %q", code, want)
		}
		if reply["error"].(map[string]any)["session"] == nil {
			t.Errorf("%s: no session", want)
		}
	}
	if writes != 0 {
		t.Fatalf("%d writes", writes)
	}
}

func TestContactSaveWantsOneConfirmedContact(t *testing.T) {
	one := func(code int, id string) map[string]any {
		return map[string]any{"Index": 0, "Response": map[string]any{"Code": code, "Contact": map[string]any{"ID": id}}}
	}
	for name, responses := range map[string]any{
		"none": []any{}, "two": []any{one(1000, "a"), one(1000, "b")}, "refused": []any{one(2001, "a")},
		"no id": []any{one(1000, "")}, "bad id": []any{one(1000, "../x")}, "not a list": "x",
	} {
		t.Run(name, func(t *testing.T) {
			f, _, session := contactFixture(t)
			f.failOn(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/contacts/v4" },
				http.StatusOK, mustJSON(t, map[string]any{"Code": 1001, "Responses": responses}))
			if code := errorCode(t, saveContact(t, session, "", vcardOf("FN:Ada"))); code != "request_failed" {
				t.Fatalf("code = %q", code)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestContactSaveRefusesBadInput(t *testing.T) {
	session := map[string]any{"login": "a", "user_id": "u", "uid": "i", "access_token": "a", "refresh_token": "r"}
	for name, text := range map[string]string{
		"empty":             "",
		"no begin":          "VERSION:4.0\r\nFN:a\r\nEND:VCARD\r\n",
		"no end":            "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:a\r\n",
		"two cards":         vcardOf("FN:a") + vcardOf("FN:b"),
		"nested":            vcardOf("FN:a", "BEGIN:VCARD"),
		"folded nested":     vcardOf("FN:a", "EN", " D:VCARD"),
		"grouped end":       vcardOf("FN:a", "item1.END:VCARD"),
		"no version":        "BEGIN:VCARD\r\nFN:a\r\nEND:VCARD\r\n",
		"version 3":         "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:a\r\nEND:VCARD\r\n",
		"two versions":      vcardOf("VERSION:4.0", "FN:a"),
		"bare CR":           vcardOf("FN:a\rNOTE:b"),
		"doubled CR":        vcardOf("FN:a\r"),
		"control character": vcardOf("FN:a\x00"),
		"delete character":  vcardOf("FN:a\x7f"),
		"no colon":          vcardOf("FN:a", "junk"),
		"bad name":          vcardOf("FN:a", "NO TE:x"),
		"no FN":             vcardOf("NOTE:x"),
		"empty FN":          vcardOf("FN: "),
		"FN only in params": vcardOf(`FN;X="a:b":`),
		"too large":         vcardOf("FN:a", "NOTE:"+strings.Repeat("x", maxContactBytes)),
	} {
		if code := errorCode(t, saveContact(t, session, "", text)); code != "invalid_request" {
			t.Errorf("%s: code = %q", name, code)
		}
	}
	if code := errorCode(t, saveContact(t, session, "../x", vcardOf("FN:a"))); code != "invalid_id" {
		t.Errorf("path id: code = %q", code)
	}
	for name, tc := range map[string]struct{ fields, code string }{
		"empty id":   {`"op":"contact_save","id":"","vcard":"x"`, "invalid_id"},
		"no ids":     {`"op":"contact_delete"`, "invalid_request"},
		"path ids":   {`"op":"contact_delete","ids":["../x"]`, "invalid_id"},
		"many ids":   {`"op":"contact_delete","ids":[` + strings.Repeat(`"a",`, 50) + `"a"]`, "invalid_batch"},
		"no session": {`"op":"contact_delete","ids":["a"]`, "session_invalid"},
	} {
		if got := codeOf(t, `{"version":1,`+tc.fields+`}`); got != tc.code {
			t.Errorf("%s code = %q, want %q", name, got, tc.code)
		}
	}
}

func isContactDelete(r *http.Request) bool {
	return r.Method == http.MethodPut && r.URL.Path == "/contacts/v4/delete"
}

func deleted(id string, code int) map[string]any {
	return map[string]any{"ID": id, "Response": map[string]any{"Code": code}}
}

func TestContactDeleteReportsEachID(t *testing.T) {
	f, _, session := contactFixture(t)
	var sent proton.DeleteContactsReq
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if !isContactDelete(r) {
			return false
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		writeJSON(w, map[string]any{"Code": 1001, "Responses": []any{deleted("b", 2501), deleted("a", 1000)}})
		return true
	})
	got := result(t, call(t, map[string]any{"op": "contact_delete", "session": session, "ids": []string{"a", "b"}}))
	want := `[{"code":null,"id":"a"},{"code":"request_failed","id":"b"}]`
	if mustJSON(t, got["outcomes"]) != want || got["session"] == nil || !slices.Equal(sent.IDs, []string{"a", "b"}) {
		t.Fatalf("contact_delete = %v, sent %v", got, sent.IDs)
	}
}

func TestContactDeleteFailsWithoutConfirmation(t *testing.T) {
	for name, body := range map[string]string{
		"no responses": `{"Code":1001}`,
		"missing id":   `{"Code":1001,"Responses":[{"ID":"a","Response":{"Code":1000}}]}`,
		"no code":      `{"Code":1001,"Responses":[{"ID":"a","Response":{"Code":1000}},{"ID":"b"}]}`,
		"not a list":   `{"Code":1001,"Responses":"x"}`,
		"not JSON":     `nonsense`,
	} {
		t.Run(name, func(t *testing.T) {
			f, _, session := contactFixture(t)
			f.failOn(isContactDelete, http.StatusOK, body)
			reply := call(t, map[string]any{"op": "contact_delete", "session": session, "ids": []string{"a", "b"}})
			if code := errorCode(t, reply); code != "request_failed" {
				t.Fatalf("code = %q", code)
			}
		})
	}
}

func TestContactWritesHandBackARotatedSession(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	serveContactCreate(t, f, alice)
	f.srv.SetAuthLife(time.Second)
	session := loginAs(t, "alice")
	time.Sleep(1500 * time.Millisecond)
	saved := result(t, saveContact(t, session, "", vcardOf("FN:Ada")))
	rotated := saved["session"].(map[string]any)
	if rotated["refresh_token"] == session["refresh_token"] {
		t.Fatal("contact_save kept the pre-refresh token")
	}
	// The test server has no delete route, so the expired token is played here.
	attempts := 0
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if !isContactDelete(r) {
			return false
		}
		attempts++
		status := http.StatusUnprocessableEntity
		if attempts == 1 {
			status = http.StatusUnauthorized
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"Code":2061,"Error":"server text"}`)
		return true
	})
	reply := call(t, map[string]any{"op": "contact_delete", "session": rotated, "ids": []string{"a"}})
	if code := errorCode(t, reply); code != "request_failed" {
		t.Fatalf("code = %q", code)
	}
	if reply["error"].(map[string]any)["session"].(map[string]any)["refresh_token"] == rotated["refresh_token"] {
		t.Fatal("contact_delete dropped the rotated session")
	}
}
