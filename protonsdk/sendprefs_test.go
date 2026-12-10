package protonsdk

import (
	"errors"
	"testing"

	"github.com/ProtonMail/gluon/rfc822"
	proton "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

func ptrTo[T any](v T) *T { return &v }

func prefsTestKey(t *testing.T, name string) *crypto.Key {
	t.Helper()
	key, err := crypto.GenerateKey(name, name+"@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// offered is a key as the API lists it for a recipient.
func offered(t *testing.T, key *crypto.Key, flags proton.KeyState) proton.PublicKey {
	t.Helper()
	armored, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return proton.PublicKey{Flags: flags, PublicKey: armored}
}

const (
	activeKey  = proton.KeyStateTrusted | proton.KeyStateActive
	retiredKey = proton.KeyStateTrusted
)

// wantPrefs is what a recipient's send preferences must come to. key is the
// key the message is encrypted to; nil means none is expected.
type wantPrefs struct {
	encrypt   bool
	signature proton.SignatureType
	scheme    proton.EncryptionScheme
	mime      rfc822.MIMEType
	key       *crypto.Key
}

func checkPrefs(t *testing.T, got proton.SendPreferences, want wantPrefs) {
	t.Helper()
	if got.Encrypt != want.encrypt {
		t.Errorf("Encrypt = %v, want %v", got.Encrypt, want.encrypt)
	}
	if got.SignatureType != want.signature {
		t.Errorf("SignatureType = %v, want %v", got.SignatureType, want.signature)
	}
	if got.EncryptionScheme != want.scheme {
		t.Errorf("EncryptionScheme = %v, want %v", got.EncryptionScheme, want.scheme)
	}
	if got.MIMEType != want.mime {
		t.Errorf("MIMEType = %q, want %q", got.MIMEType, want.mime)
	}
	switch {
	case want.key == nil && got.PubKey != nil:
		t.Errorf("PubKey = %v, want none", got.PubKey.GetKeys())
	case want.key != nil && got.PubKey == nil:
		t.Errorf("PubKey is missing, want %s", want.key.GetFingerprint())
	case want.key != nil:
		keys := got.PubKey.GetKeys()
		if len(keys) != 1 || keys[0].GetFingerprint() != want.key.GetFingerprint() {
			t.Errorf("PubKey is not the key %s", want.key.GetFingerprint())
		}
	}
}

// An outside recipient the key server has no key for follows the account's
// mail settings and then its contact card, and is cleartext unless something
// asks for more. No key is needed to decide any of these.
func TestBuildSendPrefsForAnOutsideRecipientWithoutKeys(t *testing.T) {
	signExternal := proton.MailSettings{Sign: proton.SignExternalMessagesEnabled}
	tests := []struct {
		name     string
		contact  proton.ContactSettings
		mail     proton.MailSettings
		composer rfc822.MIMEType
		want     wantPrefs
	}{
		{
			name:     "no settings send cleartext in the composer's format",
			composer: rfc822.TextHTML,
			want:     wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextHTML},
		},
		{
			name:     "a plain-text composer stays plain text",
			composer: rfc822.TextPlain,
			want:     wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextPlain},
		},
		{
			name:     "signing every external message signs in a MIME envelope",
			mail:     signExternal,
			composer: rfc822.TextHTML,
			want: wantPrefs{
				signature: proton.DetachedSignature,
				scheme:    proton.ClearMIMEScheme,
				mime:      rfc822.MultipartMixed,
			},
		},
		{
			name:     "inline signing forces plain text",
			mail:     proton.MailSettings{Sign: proton.SignExternalMessagesEnabled, PGPScheme: proton.PGPInlineScheme},
			composer: rfc822.TextHTML,
			want: wantPrefs{
				signature: proton.DetachedSignature,
				scheme:    proton.ClearScheme,
				mime:      rfc822.TextPlain,
			},
		},
		{
			name:     "a card that says not to sign beats the account setting",
			contact:  proton.ContactSettings{Sign: ptrTo(false)},
			mail:     signExternal,
			composer: rfc822.TextHTML,
			want:     wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextHTML},
		},
		{
			name:     "a card's scheme beats the account's",
			contact:  proton.ContactSettings{Sign: ptrTo(true), Scheme: ptrTo(proton.PGPMIMEScheme)},
			mail:     proton.MailSettings{PGPScheme: proton.PGPInlineScheme},
			composer: rfc822.TextHTML,
			want: wantPrefs{
				signature: proton.DetachedSignature,
				scheme:    proton.ClearMIMEScheme,
				mime:      rfc822.MultipartMixed,
			},
		},
		{
			name:     "a card's format beats the account's draft format",
			contact:  proton.ContactSettings{MIMEType: ptrTo(rfc822.TextPlain)},
			mail:     proton.MailSettings{DraftMIMEType: rfc822.TextHTML},
			composer: rfc822.TextHTML,
			want:     wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextPlain},
		},
		{
			name:     "the account's draft format beats the composer's",
			mail:     proton.MailSettings{DraftMIMEType: rfc822.TextPlain},
			composer: rfc822.TextHTML,
			want:     wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextPlain},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildSendPrefs(tt.contact, tt.mail, nil, tt.composer, false)
			if err != nil {
				t.Fatal(err)
			}
			checkPrefs(t, got, tt.want)
		})
	}
}

func TestBuildSendPrefsRefusesWhatItCannotSend(t *testing.T) {
	pinned := prefsTestKey(t, "pinned")
	other := prefsTestKey(t, "other")
	tests := []struct {
		name       string
		contact    proton.ContactSettings
		apiKeys    []proton.PublicKey
		isInternal bool
		want       error
	}{
		{
			name:    "a card that demands encryption with no key to encrypt to",
			contact: proton.ContactSettings{Encrypt: ptrTo(true)},
			want:    errNoRecipientKey,
		},
		{
			name:       "a Proton recipient the API offers no key for",
			isInternal: true,
			want:       errNoRecipientKey,
		},
		{
			name:       "a Proton recipient whose pinned key the API does not offer",
			contact:    proton.ContactSettings{Keys: []*crypto.Key{pinned}},
			apiKeys:    []proton.PublicKey{offered(t, other, activeKey)},
			isInternal: true,
			want:       errPinnedKeyReplaced,
		},
		{
			name:    "an outside recipient whose pinned key the key server replaced",
			contact: proton.ContactSettings{Keys: []*crypto.Key{pinned}},
			apiKeys: []proton.PublicKey{offered(t, other, activeKey)},
			want:    errPinnedKeyReplaced,
		},
		{
			name:    "an outside recipient whose pinned key the key server retired",
			contact: proton.ContactSettings{Keys: []*crypto.Key{pinned}},
			apiKeys: []proton.PublicKey{offered(t, other, activeKey), offered(t, pinned, retiredKey)},
			want:    errPinnedKeyReplaced,
		},
		{
			name: "a card that asks for encryption and declines untrusted keys, whose pinned key the key server replaced",
			contact: proton.ContactSettings{
				Encrypt:          ptrTo(true),
				EncryptUntrusted: ptrTo(false),
				Keys:             []*crypto.Key{pinned},
			},
			apiKeys: []proton.PublicKey{offered(t, other, activeKey)},
			want:    errPinnedKeyReplaced,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildSendPrefs(tt.contact, proton.MailSettings{}, tt.apiKeys, rfc822.TextHTML, tt.isInternal)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
	t.Run("a card with a scheme this helper does not know", func(t *testing.T) {
		contact := proton.ContactSettings{Scheme: ptrTo(proton.ClearScheme)}
		if _, err := buildSendPrefs(contact, proton.MailSettings{}, nil, rfc822.TextHTML, false); err == nil {
			t.Fatal("an unknown contact scheme was accepted")
		}
	})
}

// A Proton recipient is always encrypted and signed, to the key the API
// lists for it: an active one when there is one, the card's pin when that is
// among them, otherwise the first.
func TestBuildSendPrefsForAProtonRecipientPicksTheKey(t *testing.T) {
	first := prefsTestKey(t, "first")
	second := prefsTestKey(t, "second")
	tests := []struct {
		name    string
		contact proton.ContactSettings
		apiKeys []proton.PublicKey
		want    *crypto.Key
	}{
		{
			name:    "the first key when nothing says otherwise",
			apiKeys: []proton.PublicKey{offered(t, first, activeKey), offered(t, second, activeKey)},
			want:    first,
		},
		{
			name:    "an active key over a retired one listed before it",
			apiKeys: []proton.PublicKey{offered(t, first, retiredKey), offered(t, second, activeKey)},
			want:    second,
		},
		{
			name:    "the first key when the API marks none active",
			apiKeys: []proton.PublicKey{offered(t, first, retiredKey), offered(t, second, retiredKey)},
			want:    first,
		},
		{
			name:    "the card's pin over an earlier key",
			contact: proton.ContactSettings{Keys: []*crypto.Key{second}},
			apiKeys: []proton.PublicKey{offered(t, first, activeKey), offered(t, second, activeKey)},
			want:    second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildSendPrefs(tt.contact, proton.MailSettings{}, tt.apiKeys, rfc822.TextHTML, true)
			if err != nil {
				t.Fatal(err)
			}
			checkPrefs(t, got, wantPrefs{
				encrypt:   true,
				signature: proton.DetachedSignature,
				scheme:    proton.InternalScheme,
				mime:      rfc822.TextHTML,
				key:       tt.want,
			})
		})
	}
	t.Run("a card's format applies to a Proton recipient too", func(t *testing.T) {
		contact := proton.ContactSettings{MIMEType: ptrTo(rfc822.TextPlain)}
		got, err := buildSendPrefs(contact, proton.MailSettings{}, []proton.PublicKey{offered(t, first, activeKey)}, rfc822.TextHTML, true)
		if err != nil {
			t.Fatal(err)
		}
		checkPrefs(t, got, wantPrefs{
			encrypt:   true,
			signature: proton.DetachedSignature,
			scheme:    proton.InternalScheme,
			mime:      rfc822.TextPlain,
			key:       first,
		})
	})
}

// A card's "do not encrypt to untrusted keys" speaks only for keys the card
// does not pin. A pinned key the key server offers is one the user trusts,
// so the message is encrypted to it and signed, as it is without that
// setting.
func TestBuildSendPrefsEncryptsToAnOfferedPinnedKeyWhenTheCardDeclinesUntrustedKeys(t *testing.T) {
	pinned := prefsTestKey(t, "pinned")
	other := prefsTestKey(t, "other")
	tests := []struct {
		name    string
		contact proton.ContactSettings
		apiKeys []proton.PublicKey
	}{
		{
			name:    "the key server offers the pinned key",
			contact: proton.ContactSettings{EncryptUntrusted: ptrTo(false), Keys: []*crypto.Key{pinned}},
			apiKeys: []proton.PublicKey{offered(t, pinned, activeKey)},
		},
		{
			name: "the card asks for encryption as well",
			contact: proton.ContactSettings{
				Encrypt:          ptrTo(true),
				EncryptUntrusted: ptrTo(false),
				Keys:             []*crypto.Key{pinned},
			},
			apiKeys: []proton.PublicKey{offered(t, pinned, activeKey)},
		},
		{
			name:    "the key server offers another key before the pinned one",
			contact: proton.ContactSettings{EncryptUntrusted: ptrTo(false), Keys: []*crypto.Key{pinned}},
			apiKeys: []proton.PublicKey{offered(t, other, activeKey), offered(t, pinned, activeKey)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildSendPrefs(tt.contact, proton.MailSettings{}, tt.apiKeys, rfc822.TextHTML, false)
			if err != nil {
				t.Fatal(err)
			}
			checkPrefs(t, got, wantPrefs{
				encrypt:   true,
				signature: proton.DetachedSignature,
				scheme:    proton.PGPMIMEScheme,
				mime:      rfc822.MultipartMixed,
				key:       pinned,
			})
		})
	}
}

func TestBuildSendPrefsForAnOutsideRecipientWithAKey(t *testing.T) {
	key := prefsTestKey(t, "frank")
	replaced := prefsTestKey(t, "replaced")
	t.Run("a key the key server found is used and the message signed", func(t *testing.T) {
		got, err := buildSendPrefs(proton.ContactSettings{}, proton.MailSettings{},
			[]proton.PublicKey{offered(t, key, activeKey)}, rfc822.TextHTML, false)
		if err != nil {
			t.Fatal(err)
		}
		checkPrefs(t, got, wantPrefs{
			encrypt:   true,
			signature: proton.DetachedSignature,
			scheme:    proton.PGPMIMEScheme,
			mime:      rfc822.MultipartMixed,
			key:       key,
		})
	})
	t.Run("a card's inline scheme sends plain text", func(t *testing.T) {
		contact := proton.ContactSettings{Scheme: ptrTo(proton.PGPInlineScheme)}
		got, err := buildSendPrefs(contact, proton.MailSettings{},
			[]proton.PublicKey{offered(t, key, activeKey)}, rfc822.TextHTML, false)
		if err != nil {
			t.Fatal(err)
		}
		checkPrefs(t, got, wantPrefs{
			encrypt:   true,
			signature: proton.DetachedSignature,
			scheme:    proton.PGPInlineScheme,
			mime:      rfc822.TextPlain,
			key:       key,
		})
	})
	t.Run("a card that declines untrusted keys and pins another sends cleartext", func(t *testing.T) {
		contact := proton.ContactSettings{EncryptUntrusted: ptrTo(false), Keys: []*crypto.Key{key}}
		got, err := buildSendPrefs(contact, proton.MailSettings{},
			[]proton.PublicKey{offered(t, replaced, activeKey)}, rfc822.TextHTML, false)
		if err != nil {
			t.Fatal(err)
		}
		checkPrefs(t, got, wantPrefs{scheme: proton.ClearScheme, mime: rfc822.TextHTML})
	})
	t.Run("a key pinned on the card alone is used without the key server", func(t *testing.T) {
		contact := proton.ContactSettings{
			Encrypt: ptrTo(true),
			Scheme:  ptrTo(proton.PGPInlineScheme),
			Keys:    []*crypto.Key{key},
		}
		got, err := buildSendPrefs(contact, proton.MailSettings{}, nil, rfc822.TextHTML, false)
		if err != nil {
			t.Fatal(err)
		}
		checkPrefs(t, got, wantPrefs{
			encrypt:   true,
			signature: proton.DetachedSignature,
			scheme:    proton.PGPInlineScheme,
			mime:      rfc822.TextPlain,
			key:       key,
		})
	})
}
