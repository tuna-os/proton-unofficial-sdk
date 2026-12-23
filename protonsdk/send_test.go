package protonsdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/gluon/rfc822"
	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

const attachmentText = "attachment payload"

func sendRequest(session map[string]any, to []map[string]any, overrides map[string]any) map[string]any {
	request := map[string]any{
		"op":                 "send",
		"session":            session,
		"sender":             "alice@proton.local",
		"sender_name":        "Alice",
		"to":                 to,
		"cc":                 []map[string]any{},
		"bcc":                []map[string]any{},
		"reply_tos":          []map[string]any{},
		"subject":            "Greetings",
		"body_html":          "<p>Hello <b>there</b></p>",
		"delivery":           "ordinary",
		"ordinary_confirmed": true,
		"attachments": []map[string]any{{
			"name": "note.txt", "mime_type": "text/plain", "cid": nil,
			"data": base64.StdEncoding.EncodeToString([]byte(attachmentText)),
		}},
	}
	for key, value := range overrides {
		request[key] = value
	}
	return request
}

func to(address string) []map[string]any {
	return []map[string]any{{"name": "", "address": address}}
}

func inboxOf(t *testing.T, session map[string]any) []any {
	t.Helper()
	return result(t, call(t, map[string]any{"op": "sync", "session": session, "limit": 10}))["messages"].([]any)
}

func TestSendToProtonRecipientsEncryptsAndHonoursBcc(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	f.user("bob")
	f.user("carol")
	alice := loginAs(t, "alice")

	got := result(t, call(t, sendRequest(alice, to("bob@proton.local"), map[string]any{
		"bcc":        []map[string]any{{"name": "Carol", "address": "carol@proton.local"}},
		"message_id": "<greetings-1@proton.local>",
	})))
	if got["message_id"] != "greetings-1@proton.local" || got["internal_recipients"] != float64(2) || got["external_recipients"] != float64(0) {
		t.Fatalf("send result = %v", got)
	}
	sentID := got["sent_mail"].(string)
	// The in-process server leaves Time unset on a sent copy; the live API
	// stamps it. Only the field's type is the contract here.
	if _, ok := got["sent_date_ms"].(float64); !ok {
		t.Fatalf("sent_date_ms = %v", got["sent_date_ms"])
	}
	request := f.lastSend()
	if len(request.Packages) != 1 || request.Packages[0].Type != proton.InternalScheme || len(request.Packages[0].Addresses) != 2 {
		t.Fatalf("packages = %+v", request.Packages)
	}
	for address, recipient := range request.Packages[0].Addresses {
		if recipient.BodyKeyPacket == "" || len(recipient.AttachmentKeyPackets) != 1 || request.Packages[0].BodyKey != nil {
			t.Fatalf("%s is not end-to-end encrypted: %+v", address, recipient)
		}
	}

	sent := result(t, call(t, map[string]any{"op": "sync", "session": alice, "folder": proton.SentLabel, "limit": 10}))
	if !slices.Contains(ids(sent["messages"].([]any)), sentID) {
		t.Fatalf("the server did not file %s in Sent: %v", sentID, sent["messages"])
	}

	for _, name := range []string{"bob", "carol"} {
		session := loginAs(t, name)
		inbox := inboxOf(t, session)
		if len(inbox) != 1 {
			t.Fatalf("%s inbox = %v", name, inbox)
		}
		reply := result(t, call(t, map[string]any{"op": "message", "session": session, "id": ids(inbox)[0]}))
		parts := mimeParts(t, decodeMIME(t, reply["mime"]))
		if len(parts) != 2 || parts[0][0] != "text/html" || !strings.Contains(parts[0][2], "Hello <b>there</b>") {
			t.Fatalf("%s body parts = %v", name, parts)
		}
		if parts[1][1] != "attachment" || parts[1][2] != attachmentText {
			t.Fatalf("%s attachment part = %v", name, parts[1])
		}
		rows := reply["attachments"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["name"] != "note.txt" || rows[0].(map[string]any)["data"] != nil {
			t.Fatalf("%s attachment rows = %v", name, rows)
		}
	}
}

func TestSendToAnExternalRecipientInCleartext(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := loginAs(t, "alice")
	var draftBody []byte
	f.setIntercept(func(_ http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.Method == http.MethodPost && r.URL.Path == draftsPath {
			draftBody, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(draftBody))
		}
		return false
	})

	got := result(t, call(t, sendRequest(alice, to("dave@example.com"), map[string]any{
		"reply_tos": []map[string]any{{"name": "Replies", "address": "replies@proton.local"}},
	})))
	if got["internal_recipients"] != float64(0) || got["external_recipients"] != float64(1) {
		t.Fatalf("counts = %v", got)
	}
	if !strings.HasSuffix(got["message_id"].(string), "@proton.local") {
		t.Fatalf("generated message_id = %v", got["message_id"])
	}
	var draft struct {
		Message struct {
			ReplyTos []struct{ Name, Address string }
			Body     string
		}
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatalf("draft create body: %v", err)
	}
	if len(draft.Message.ReplyTos) != 1 || draft.Message.ReplyTos[0].Address != "replies@proton.local" {
		t.Fatalf("draft Reply-To = %+v", draft.Message.ReplyTos)
	}
	if !strings.HasPrefix(draft.Message.Body, "-----BEGIN PGP MESSAGE-----") {
		t.Fatal("the draft body must be stored encrypted")
	}
	request := f.lastSend()
	if len(request.Packages) != 1 {
		t.Fatalf("packages = %+v", request.Packages)
	}
	pkg := request.Packages[0]
	recipient := pkg.Addresses["dave@example.com"]
	if pkg.Type != proton.ClearScheme || recipient == nil || recipient.BodyKeyPacket != "" || pkg.BodyKey == nil || len(pkg.AttachmentKeys) != 1 {
		t.Fatalf("cleartext package = %+v", pkg)
	}
	key, err := base64.StdEncoding.DecodeString(pkg.BodyKey.Key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(pkg.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := crypto.NewSessionKeyFromToken(key, pkg.BodyKey.Algorithm).Decrypt(data)
	if err != nil {
		t.Fatalf("server could not open the cleartext package: %v", err)
	}
	if plain.GetString() != "<p>Hello <b>there</b></p>" {
		t.Fatalf("cleartext body = %q", plain.GetString())
	}
	meta := f.account("alice").metadata(t, got["sent_mail"].(string))
	if !slices.Contains(meta.LabelIDs, proton.SentLabel) {
		t.Fatalf("sent copy labels = %v", meta.LabelIDs)
	}
}

func TestSendToAnExternalRecipientWithAKeyUsesPGPMIME(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := loginAs(t, "alice")
	key, err := crypto.GenerateKey("Erin", "erin@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.externalKeys["erin@example.org"] = public
	f.mu.Unlock()

	got := result(t, call(t, sendRequest(alice, to("erin@example.org"), map[string]any{"delivery": "secure", "ordinary_confirmed": false})))
	if got["external_recipients"] != float64(1) {
		t.Fatalf("counts = %v", got)
	}
	pkg := f.lastSend().Packages[0]
	recipient := pkg.Addresses["erin@example.org"]
	if pkg.Type != proton.PGPMIMEScheme || pkg.MIMEType != rfc822.MultipartMixed || recipient == nil || pkg.BodyKey != nil {
		t.Fatalf("PGP/MIME package = %+v", pkg)
	}
	keyPacket, err := base64.StdEncoding.DecodeString(recipient.BodyKeyPacket)
	if err != nil {
		t.Fatal(err)
	}
	ring, err := crypto.NewKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	sessionKey, err := ring.DecryptSessionKey(keyPacket)
	if err != nil {
		t.Fatalf("recipient key cannot open the body key: %v", err)
	}
	data, _ := base64.StdEncoding.DecodeString(pkg.Body)
	plain, err := sessionKey.Decrypt(data)
	if err != nil {
		t.Fatal(err)
	}
	parts := mimeParts(t, plain.GetString())
	if len(parts) != 2 || parts[0][0] != "text/html" || parts[1][2] != attachmentText {
		t.Fatalf("encrypted MIME parts = %v", parts)
	}
}

// pinnedCard is a contact's vCard as Proton's clients write it: one address
// whose mail must be encrypted to the key the card pins.
func pinnedCard(t *testing.T, address string, key *crypto.Key) string {
	t.Helper()
	public, err := key.GetPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Frank\r\n" +
		"item1.EMAIL:" + address + "\r\n" +
		"item1.KEY:data:application/pgp-keys;base64," + base64.StdEncoding.EncodeToString(public) + "\r\n" +
		"item1.X-PM-ENCRYPT:true\r\nitem1.X-PM-SIGN:true\r\n" +
		"END:VCARD\r\n"
}

// serveContact answers the helper's contact lookups with one contact for
// address, whose signed card is card under signer's signature.
func (f *fixture) serveContact(address, card string, signer *crypto.KeyRing) {
	f.t.Helper()
	signature, err := signer.SignDetached(crypto.NewPlainMessageFromString(card))
	if err != nil {
		f.t.Fatal(err)
	}
	armored, err := signature.GetArmored()
	if err != nil {
		f.t.Fatal(err)
	}
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		var reply map[string]any
		switch {
		case r.Method != http.MethodGet:
			return false
		case r.URL.Path == "/contacts/v4/emails":
			reply = map[string]any{"Code": 1000, "Total": 1, "ContactEmails": []map[string]any{
				{"ID": "email1", "Email": address, "ContactID": "contact1"},
			}}
		case r.URL.Path == "/contacts/v4/contact1":
			reply = map[string]any{"Code": 1000, "Contact": map[string]any{"ID": "contact1", "Cards": []map[string]any{
				{"Type": proton.CardTypeSigned, "Data": card, "Signature": armored},
			}}}
		default:
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
		return true
	})
}

func TestSendFollowsTheContactCardOrRefuses(t *testing.T) {
	t.Run("a card that spells the address in another case still applies", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		key, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		f.serveContact("Frank@Example.org", pinnedCard(t, "Frank@Example.org", key), f.account("alice").userKR)

		result(t, call(t, sendRequest(alice, to("frank@example.org"), nil)))
		pkg := f.lastSend().Packages[0]
		recipient := pkg.Addresses["frank@example.org"]
		if pkg.Type != proton.PGPMIMEScheme || recipient == nil || pkg.BodyKey != nil {
			t.Fatalf("a contact whose card demands encryption got package %+v", pkg)
		}
		keyPacket, err := base64.StdEncoding.DecodeString(recipient.BodyKeyPacket)
		if err != nil {
			t.Fatal(err)
		}
		ring, err := crypto.NewKeyRing(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ring.DecryptSessionKey(keyPacket); err != nil {
			t.Fatalf("the pinned key cannot open the body key: %v", err)
		}
	})
	t.Run("a card the account's keys did not sign refuses the send", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		key, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		stranger, err := crypto.NewKeyRing(key)
		if err != nil {
			t.Fatal(err)
		}
		f.serveContact("frank@example.org", pinnedCard(t, "frank@example.org", key), stranger)

		if code := errorCode(t, call(t, sendRequest(alice, to("frank@example.org"), nil))); code != "send_failed" {
			t.Fatalf("code = %q, want send_failed", code)
		}
		if f.sendCount() != 0 || len(draftsOf(t, f)) != 0 {
			t.Fatal("a send refused over its contact card wrote something")
		}
	})
	// The card pins one key and the key server answers with another: for an
	// outside address as WKD would, for a Proton address with the account's
	// own key.
	for name, recipient := range map[string]string{
		"a pinned key the key server replaced refuses an outside recipient": "frank@example.org",
		"a pinned key the key server replaced refuses a Proton recipient":   "bob@proton.local",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			f.user("bob")
			alice := loginAs(t, "alice")
			pinned, err := crypto.GenerateKey("Frank", recipient, "x25519", 0)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.externalKeys["frank@example.org"] = armoredPublic(t, "frank@example.org")
			f.mu.Unlock()
			f.serveContact(recipient, pinnedCard(t, recipient, pinned), f.account("alice").userKR)

			for _, delivery := range []string{deliveryOrdinary, deliverySecure} {
				reply := call(t, sendRequest(alice, to(recipient), map[string]any{"delivery": delivery}))
				if code := errorCode(t, reply); code != "send_failed" {
					t.Fatalf("%s delivery: code = %q, want send_failed", delivery, code)
				}
			}
			if f.sendCount() != 0 || len(draftsOf(t, f)) != 0 {
				t.Fatal("a send refused over a replaced key wrote something")
			}
		})
	}
	t.Run("a pinned key the key server also offers is used", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		key, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		public, err := key.GetArmoredPublicKey()
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.externalKeys["frank@example.org"] = public
		f.mu.Unlock()
		f.serveContact("frank@example.org", pinnedCard(t, "frank@example.org", key), f.account("alice").userKR)

		result(t, call(t, sendRequest(alice, to("frank@example.org"), map[string]any{"delivery": deliverySecure})))
		pkg := f.lastSend().Packages[0]
		recipient := pkg.Addresses["frank@example.org"]
		if pkg.Type != proton.PGPMIMEScheme || recipient == nil || pkg.BodyKey != nil {
			t.Fatalf("a contact whose pinned key is still served got package %+v", pkg)
		}
		keyPacket, err := base64.StdEncoding.DecodeString(recipient.BodyKeyPacket)
		if err != nil {
			t.Fatal(err)
		}
		ring, err := crypto.NewKeyRing(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ring.DecryptSessionKey(keyPacket); err != nil {
			t.Fatalf("the pinned key cannot open the body key: %v", err)
		}
	})
}

// armoredPublic is a fresh key for address, as a key server would serve it.
func armoredPublic(t *testing.T, address string) string {
	t.Helper()
	key, err := crypto.GenerateKey("Someone", address, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return public
}

// A card may say not to encrypt to keys it does not pin. Then a replaced key
// is not a refusal: nothing is encrypted to it, so the recipient gets
// cleartext, which secure delivery refuses on its own.
func TestAReplacedPinnedKeyIsNotUsedWhenTheCardDeclinesUntrustedKeys(t *testing.T) {
	pinned, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	served := []proton.PublicKey{{Flags: proton.KeyStateTrusted | proton.KeyStateActive, PublicKey: armoredPublic(t, "frank@example.org")}}
	no := false
	card := proton.ContactSettings{Keys: []*crypto.Key{pinned}, EncryptUntrusted: &no}

	prefs, err := buildSendPrefs(card, proton.MailSettings{}, served, rfc822.TextHTML, false)
	if err != nil {
		t.Fatalf("a card that declines untrusted keys refused the send: %v", err)
	}
	if prefs.Encrypt || prefs.PubKey != nil {
		t.Fatalf("prefs = %+v, want cleartext with no key", prefs)
	}

	card.EncryptUntrusted = nil
	if _, err := buildSendPrefs(card, proton.MailSettings{}, served, rfc822.TextHTML, false); !errors.Is(err, errPinnedKeyReplaced) {
		t.Fatalf("err = %v, want errPinnedKeyReplaced", err)
	}
}

// The key server may still list a key it no longer wants mail encrypted to:
// its owner marked it obsolete or compromised and made another key the
// active one. A pin on such a key is a pin on a replaced key.
func TestAPinnedKeyTheKeyServerRetiredIsNotUsed(t *testing.T) {
	generate := func() (*crypto.Key, string) {
		key, err := crypto.GenerateKey("Frank", "frank@example.org", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		public, err := key.GetArmoredPublicKey()
		if err != nil {
			t.Fatal(err)
		}
		return key, public
	}
	retired, retiredPublic := generate()
	current, currentPublic := generate()
	usesKey := func(prefs proton.SendPreferences, key *crypto.Key) bool {
		return prefs.Encrypt && prefs.PubKey != nil && prefs.PubKey.CountEntities() == 1 &&
			prefs.PubKey.GetKeys()[0].GetFingerprint() == key.GetFingerprint()
	}

	for name, retiredFlags := range map[string]proton.KeyState{
		"obsolete":    proton.KeyStateTrusted,
		"compromised": 0,
	} {
		served := []proton.PublicKey{
			{Flags: retiredFlags, PublicKey: retiredPublic},
			{Flags: proton.KeyStateTrusted | proton.KeyStateActive, PublicKey: currentPublic},
		}
		for _, isInternal := range []bool{false, true} {
			card := proton.ContactSettings{Keys: []*crypto.Key{retired}}
			if _, err := buildSendPrefs(card, proton.MailSettings{}, served, rfc822.TextHTML, isInternal); !errors.Is(err, errPinnedKeyReplaced) {
				t.Fatalf("%s pinned key, internal %v: err = %v, want errPinnedKeyReplaced", name, isInternal, err)
			}

			// Once the card pins the active key as well, that one is used.
			card.Keys = []*crypto.Key{retired, current}
			prefs, err := buildSendPrefs(card, proton.MailSettings{}, served, rfc822.TextHTML, isInternal)
			if err != nil {
				t.Fatalf("%s pinned key beside the active one, internal %v: %v", name, isInternal, err)
			}
			if !usesKey(prefs, current) {
				t.Fatalf("%s pinned key beside the active one, internal %v: prefs = %+v, want the active key", name, isInternal, prefs)
			}
		}
	}

	// A reply that marks no key active says nothing about which to prefer,
	// so the pinned key is still used.
	unmarked := []proton.PublicKey{{PublicKey: retiredPublic}}
	card := proton.ContactSettings{Keys: []*crypto.Key{retired}}
	prefs, err := buildSendPrefs(card, proton.MailSettings{}, unmarked, rfc822.TextHTML, false)
	if err != nil {
		t.Fatalf("a pinned key in a reply without active marks refused the send: %v", err)
	}
	if !usesKey(prefs, retired) {
		t.Fatalf("prefs = %+v, want the pinned key", prefs)
	}
}

func TestSendRefusesBeforeWritingAnything(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := loginAs(t, "alice")
	cases := map[string]struct {
		request map[string]any
		want    string
	}{
		"secure to a keyless outsider": {sendRequest(alice, to("dave@example.com"), map[string]any{"delivery": "secure"}), "confidential_send_unsupported"},
		"ordinary without consent":     {sendRequest(alice, to("dave@example.com"), map[string]any{"ordinary_confirmed": false}), "ordinary_delivery_requires_consent"},
		"no recipients":                {sendRequest(alice, []map[string]any{}, nil), "invalid_recipient"},
		"malformed recipient":          {sendRequest(alice, to("not an address"), nil), "invalid_recipient"},
		"someone else's sender":        {sendRequest(alice, to("dave@example.com"), map[string]any{"sender": "mallory@proton.local"}), "sender_unknown"},
		"undecodable attachment":       {sendRequest(alice, to("dave@example.com"), map[string]any{"attachments": []map[string]any{{"name": "x", "mime_type": "text/plain", "cid": nil, "data": "!!"}}}), "attachment_failed"},
		"malformed attachment cid":     {sendRequest(alice, to("dave@example.com"), map[string]any{"attachments": []map[string]any{{"name": "x", "mime_type": "image/png", "cid": "my img>x", "data": ""}}}), "attachment_failed"},
		"unknown delivery":             {sendRequest(alice, to("dave@example.com"), map[string]any{"delivery": "whenever"}), "invalid_request"},
		"unknown field":                {sendRequest(alice, to("dave@example.com"), map[string]any{"priority": "high"}), "invalid_request"},
	}
	for name, tc := range cases {
		if got := errorCode(t, call(t, tc.request)); got != tc.want {
			t.Errorf("%s: code = %q, want %q", name, got, tc.want)
		}
	}
	if f.sendCount() != 0 {
		t.Fatal("a refused send reached the submit endpoint")
	}
	drafts := result(t, call(t, map[string]any{"op": "sync", "session": alice, "folder": proton.DraftsLabel, "limit": 10}))
	if len(drafts["messages"].([]any)) != 0 {
		t.Fatalf("a refused send left drafts: %v", drafts["messages"])
	}
}

func TestSendRefusesAMalformedMessageID(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := loginAs(t, "alice")
	for _, id := range []string{"<a@b", "a@b>", "<<a@b>>"} {
		request := sendRequest(alice, to("bob@example.com"), map[string]any{"message_id": id})
		if got := errorCode(t, call(t, request)); got != "invalid_request" {
			t.Errorf("message_id %q: code = %q, want invalid_request", id, got)
		}
	}
	if f.sendCount() != 0 {
		t.Fatal("a malformed message_id reached the submit endpoint")
	}
}

// draftsOf lists the account's drafts directly.
func draftsOf(t *testing.T, f *fixture) []string {
	t.Helper()
	alice := f.account("alice")
	metas, err := alice.client.GetMessageMetadataPage(context.Background(), 0, pageSize, proton.MessageFilter{LabelID: proton.DraftsLabel})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(metas))
	for i, meta := range metas {
		out[i] = meta.ID
	}
	return out
}

func isSubmit(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, sendPathPrefix) &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, sendPathPrefix), "/") && r.URL.Path != sendPathPrefix+"import"
}

// A cid goes between the brackets of a Content-ID header, so only a bare
// msg-id-shaped token may pass; send and save_draft both refuse the rest.
func TestAttachmentCIDMustBeABareToken(t *testing.T) {
	for _, cid := range []string{"my img>x", "a b", "a>b", "a<b", "a\r\nb", "a\tb", "<<a>>", "logo>", "<logo", "<", ">", "caf\u00e9", "", " <> ", strings.Repeat("a", maxMessageIDBytes+1)} {
		if staged, ok := stageAttachments([]sendAttachment{{Name: "x.png", MIMEType: "image/png", CID: &cid}}); ok {
			t.Errorf("cid %.20q staged as %.20q, want it refused", cid, staged[0].cid)
		}
	}
	for _, cid := range []string{"logo", "<logo@example.com>", " logo@example.com "} {
		staged, ok := stageAttachments([]sendAttachment{{Name: "x.png", MIMEType: "image/png", CID: &cid}})
		if want := strings.Trim(cid, " <>"); !ok || staged[0].cid != want || staged[0].disposition != proton.InlineDisposition {
			t.Errorf("cid %q staged as %+v, %v, want inline %q", cid, staged, ok, want)
		}
	}
}

// drop closes the connection without a response, as a lost link would.
func drop(t *testing.T, w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func TestSendFailureModes(t *testing.T) {
	t.Run("a refusal is definite and removes the draft", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"Code":2500,"Error":"server-side detail that must not leak"}`))
			return true
		})
		reply := call(t, sendRequest(alice, to("dave@example.com"), nil))
		if got := errorCode(t, reply); got != "send_failed" {
			t.Fatalf("code = %q", got)
		}
		if detail := reply["error"].(map[string]any); detail["session"] == nil || len(detail) != 2 {
			t.Fatalf("error detail = %v", detail)
		}
		if drafts := draftsOf(t, f); len(drafts) != 0 {
			t.Fatalf("draft survived a definite failure: %v", drafts)
		}
	})
	t.Run("too large is named", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"Code":2024,"Error":"too large"}`))
			return true
		})
		if got := errorCode(t, call(t, sendRequest(alice, to("dave@example.com"), nil))); got != "message_too_large" {
			t.Fatalf("code = %q", got)
		}
	})
	t.Run("a lost submit is uncertain and keeps the draft", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			drop(t, w)
			return true
		})
		if got := errorCode(t, call(t, sendRequest(alice, to("dave@example.com"), nil))); got != "send_uncertain" {
			t.Fatalf("code = %q", got)
		}
		if drafts := draftsOf(t, f); len(drafts) != 1 {
			t.Fatalf("an uncertain send must keep its draft: %v", drafts)
		}
	})
	t.Run("a lost reply to a submit that went through is a success", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		delivered := false
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			// The first attempt reaches the server; every answer is lost.
			if !delivered {
				delivered = true
				forward(&discardWriter{header: http.Header{}})
			}
			drop(t, w)
			return true
		})
		got := result(t, call(t, sendRequest(alice, to("dave@example.com"), nil)))
		if got["sent_mail"] == "" {
			t.Fatalf("result = %v", got)
		}
	})
	t.Run("a refusal of a retried submit never deletes the sent copy", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		attempts := 0
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			attempts++
			if attempts == 1 {
				// Delivered, but the answer is lost: the client retries.
				forward(&discardWriter{header: http.Header{}})
				drop(t, w)
				return true
			}
			// The retry is refused because the draft is already sent.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"Code":2500,"Error":"already sent"}`))
			return true
		})
		got := result(t, call(t, sendRequest(alice, to("dave@example.com"), nil)))
		if attempts < 2 {
			t.Fatalf("the submit was not retried (%d attempt)", attempts)
		}
		meta := f.account("alice").metadata(t, got["sent_mail"].(string))
		if !slices.Contains(meta.LabelIDs, proton.SentLabel) {
			t.Fatalf("sent copy labels = %v", meta.LabelIDs)
		}
	})
	t.Run("a submit that outlives the budget is uncertain", func(t *testing.T) {
		f := newFixture(t)
		f.user("alice")
		alice := loginAs(t, "alice")
		f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
			if !isSubmit(r) {
				return false
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
			return true
		})
		reply := callWithin(t, 3*time.Second, sendRequest(alice, to("dave@example.com"), nil))
		if got := errorCode(t, reply); got != "send_uncertain" {
			t.Fatalf("code = %q", got)
		}
	})
}

func TestTokenRotationReachesTheReply(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	f.srv.SetAuthLife(time.Second)
	session := loginAs(t, "alice")
	time.Sleep(1500 * time.Millisecond)

	got := result(t, call(t, map[string]any{"op": "sync", "session": session, "limit": 1}))
	rotated := got["session"].(map[string]any)
	if rotated["access_token"] == session["access_token"] || rotated["refresh_token"] == session["refresh_token"] {
		t.Fatal("the reply still carries the pre-refresh tokens")
	}
	if rotated["key_pass"] != session["key_pass"] || rotated["login"] != "alice" {
		t.Fatalf("rotation lost session fields: %v", rotated)
	}
	// The old refresh token is spent: a caller that dropped the rotated
	// session would be signed out.
	time.Sleep(1500 * time.Millisecond)
	if code := errorCode(t, call(t, map[string]any{"op": "sync", "session": session, "limit": 1})); code != "session_revoked" {
		t.Fatalf("stale session code = %q", code)
	}
	// A failure after a rotation still hands the new session back.
	reply := call(t, map[string]any{"op": "sync", "session": rotated, "folder": "bm9wZQ==", "limit": 1})
	if errorCode(t, reply) != "folder_not_found" {
		t.Fatalf("reply = %v", reply)
	}
	again := reply["error"].(map[string]any)["session"].(map[string]any)
	if again["refresh_token"] == rotated["refresh_token"] {
		t.Fatal("the error reply dropped the rotated session")
	}
}

// failOn answers requests matching match with the given status and body.
func (f *fixture) failOn(match func(*http.Request) bool, status int, body string) {
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if !match(r) {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	})
}

func isDraftCreate(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/mail/v4/messages"
}

func TestSendDraftCreateRefusals(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"too large":          {http.StatusUnprocessableEntity, `{"Code":2024,"Error":"secret detail"}`, "message_too_large"},
		"human verification": {http.StatusUnprocessableEntity, `{"Code":9001,"Error":"secret detail"}`, "human_verification_required"},
		"other refusal":      {http.StatusUnprocessableEntity, `{"Code":2500,"Error":"secret detail"}`, "send_failed"},
		"server error":       {http.StatusInternalServerError, `{"Code":0,"Error":"secret detail"}`, "transport_failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			alice := loginAs(t, "alice")
			f.failOn(isDraftCreate, tc.status, tc.body)
			reply := call(t, sendRequest(alice, to("dave@example.com"), nil))
			if got := errorCode(t, reply); got != tc.want {
				t.Fatalf("code = %q, want %q", got, tc.want)
			}
			if raw, _ := json.Marshal(reply); strings.Contains(string(raw), "secret detail") {
				t.Fatalf("server text leaked: %s", raw)
			}
			if f.sendCount() != 0 {
				t.Fatal("a refused draft reached submit")
			}
			f.setIntercept(nil)
			if drafts := draftsOf(t, f); len(drafts) != 0 {
				t.Fatalf("drafts = %v", drafts)
			}
		})
	}
}

func TestSendPreSubmitFailures(t *testing.T) {
	paths := map[string]func(*http.Request) bool{
		"mail settings": func(r *http.Request) bool { return r.URL.Path == "/mail/v4/settings" },
		"public keys":   func(r *http.Request) bool { return r.URL.Path == "/core/v4/keys" },
	}
	statuses := map[string]struct {
		status int
		body   string
		want   string
	}{
		"server error": {http.StatusInternalServerError, `{"Code":0,"Error":"secret detail"}`, "transport_failed"},
		"unexpected":   {http.StatusUnprocessableEntity, `{"Code":2500,"Error":"secret detail"}`, "send_failed"},
	}
	for pname, match := range paths {
		for sname, tc := range statuses {
			t.Run(pname+" "+sname, func(t *testing.T) {
				f := newFixture(t)
				f.user("alice")
				alice := loginAs(t, "alice")
				f.failOn(match, tc.status, tc.body)
				reply := call(t, sendRequest(alice, to("dave@example.com"), nil))
				if got := errorCode(t, reply); got != tc.want {
					t.Fatalf("code = %q, want %q", got, tc.want)
				}
				if raw, _ := json.Marshal(reply); strings.Contains(string(raw), "secret detail") {
					t.Fatalf("server text leaked: %s", raw)
				}
				f.setIntercept(nil)
				if drafts := draftsOf(t, f); len(drafts) != 0 {
					t.Fatalf("drafts = %v", drafts)
				}
				if f.sendCount() != 0 {
					t.Fatal("reached submit")
				}
			})
		}
	}
}

func TestSendAttachmentUploadFailureDiscardsDraft(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"refused":      {http.StatusUnprocessableEntity, `{"Code":2500,"Error":"secret detail"}`, "attachment_failed"},
		"server error": {http.StatusInternalServerError, `{"Code":0,"Error":"secret detail"}`, "transport_failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			alice := loginAs(t, "alice")
			f.failOn(func(r *http.Request) bool {
				return r.Method == http.MethodPost && r.URL.Path == "/mail/v4/attachments"
			}, tc.status, tc.body)
			reply := call(t, sendRequest(alice, to("dave@example.com"), nil))
			if got := errorCode(t, reply); got != tc.want {
				t.Fatalf("code = %q, want %q", got, tc.want)
			}
			f.setIntercept(nil)
			if drafts := draftsOf(t, f); len(drafts) != 0 {
				t.Fatalf("draft not discarded: %v", drafts)
			}
			if f.sendCount() != 0 {
				t.Fatal("reached submit")
			}
		})
	}
}
