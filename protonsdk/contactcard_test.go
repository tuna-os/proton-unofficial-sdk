package protonsdk

import (
	"strings"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// A send follows the settings a contact card has for the address, so it does
// not go out when one of them cannot be read.
func TestSendRefusesAContactItCannotRead(t *testing.T) {
	const address = "frank@example.org"
	key, err := crypto.GenerateKey("Frank", address, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	good := pinnedCard(t, address, key)
	keyStart := "item1.KEY:data:application/pgp-keys;base64,"
	swap := func(old, replacement string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("the card has no %q", old)
		}
		return strings.Replace(good, old, replacement, 1)
	}
	noEncrypt := swap("item1.X-PM-ENCRYPT:true\r\nitem1.X-PM-SIGN:true\r\n", "")

	for name, card := range map[string]string{
		"key with an open quote":         swap("item1.KEY:", `item1.KEY;X="a:`),
		"key without encryption asked":   strings.Replace(noEncrypt, "item1.KEY:", `item1.KEY;X="a:`, 1),
		"key without a value":            swap(keyStart, "item1.KEY;PREF=1\r\nitem1.X-REST:"),
		"key without a colon":            swap(keyStart, "item1.KEY\r\nitem1.X-REST:"),
		"key that is no data":            swap(keyStart, "item1.KEY:https://example.org/key\r\nitem1.X-REST:"),
		"key that is not base64":         swap(keyStart, keyStart+"!"),
		"key that is no key":             swap(keyStart, keyStart+"AAAA\r\nitem1.X-REST:"),
		"second key":                     swap("item1.X-PM-SIGN", "item1.KEY;X=\"a:b\r\nitem1.X-PM-SIGN"),
		"folded key":                     swap("item1.KEY:", "item1.KE\r\n Y;X=\"a:"),
		"key with a space in its name":   swap("item1.KEY:", "item1.KEY :"),
		"key with the group in capitals": swap("item1.KEY:", "ITEM1.KEY:"),
		"encryption setting":             swap("item1.X-PM-ENCRYPT:", `item1.X-PM-ENCRYPT;X="a:`),
		"encryption value":               swap("item1.X-PM-ENCRYPT:true", "item1.X-PM-ENCRYPT:maybe"),
		"address":                        swap("item1.EMAIL:", `item1.EMAIL;X="a:`),
		"another address only":           swap(address, "eve@example.org"),
		"past the end":                   good + "item1.KEY:x\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			alice := loginAs(t, "alice")
			f.serveContact(address, card, f.account("alice").userKR)
			for _, delivery := range []string{deliveryOrdinary, deliverySecure} {
				reply := call(t, sendRequest(alice, to(address), map[string]any{"delivery": delivery}))
				if code := errorCode(t, reply); code != "contact_unreadable" {
					t.Fatalf("%s delivery: code = %q, want contact_unreadable", delivery, code)
				}
			}
			if f.sendCount() != 0 || len(draftsOf(t, f)) != 0 {
				t.Fatal("a refused send wrote something")
			}
		})
	}
}

// What does not concern the address does not stop a send to it.
func TestSendIgnoresOtherPartsOfTheContact(t *testing.T) {
	const address = "frank@example.org"
	key, err := crypto.GenerateKey("Frank", address, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	good := pinnedCard(t, address, key)
	for name, extra := range map[string]string{
		"another address's key": "item2.EMAIL:eve@example.org\r\nitem2.KEY;X=\"a:b\r\n",
		"another property":      "item1.NOTE;X=\"a:b\r\nno property at all\r\n",
		"folded key":            "item1.X-ABLABEL:KEY\r\n ;X=\"a:b\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			alice := loginAs(t, "alice")
			card := strings.Replace(good, "FN:Frank\r\n", "FN:Frank\r\n"+extra, 1)
			f.serveContact(address, card, f.account("alice").userKR)
			result(t, call(t, sendRequest(alice, to(address), map[string]any{"delivery": deliverySecure})))
		})
	}
}
