//go:build live

// Live checks against a real Proton account. Not compiled by `go test ./...`;
// run by hand, see docs/live-testing.md:
//
//	PROTON_LIVE_SESSION=session.json go test -tags live -run Live ./protonsdk -v
//
// The test never signs in, so it never meets the CAPTCHA: it resumes the
// session a person saved with cmd/proton-live-login. Anything that changes
// state touches only objects this test created, and removes them again.
package protonsdk

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const runbook = "docs/live-testing.md"

type liveClient struct {
	t    *testing.T
	path string
	sess map[string]any
}

// call sends one request through the public entry point and returns the
// result map and the error code ("" on success). A rotated session in the
// reply is kept, and saved back to the file, because Proton invalidates the
// old refresh token on rotation.
func (c *liveClient) call(op string, fields map[string]any) (map[string]any, string) {
	c.t.Helper()
	req := map[string]any{"version": ProtocolVersion, "op": op, "session": c.sess}
	for k, v := range fields {
		req[k] = v
	}
	raw, err := json.Marshal(req)
	if err != nil {
		c.t.Fatal(err)
	}
	var reply struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Code    string         `json:"code"`
			Session map[string]any `json:"session"`
		} `json:"error"`
	}
	if err := json.Unmarshal(RequestBytes(raw), &reply); err != nil {
		c.t.Fatalf("%s: reply is not an envelope: %v", op, err)
	}
	if next, ok := reply.Result["session"].(map[string]any); ok {
		c.keep(next)
	}
	if reply.Error != nil {
		if reply.Error.Session != nil {
			c.keep(reply.Error.Session)
		}
		return nil, reply.Error.Code
	}
	return reply.Result, ""
}

func (c *liveClient) keep(next map[string]any) {
	c.sess = next
	if data, err := json.Marshal(next); err == nil {
		_ = os.WriteFile(c.path, data, 0o600)
	}
}

// must calls and fails the subtest on an error code.
func (c *liveClient) must(op string, fields map[string]any) map[string]any {
	c.t.Helper()
	result, code := c.call(op, fields)
	if code != "" {
		c.t.Fatalf("%s failed with %q", op, code)
	}
	return result
}

func list(v any) []any { l, _ := v.([]any); return l }

func str(v any) string { s, _ := v.(string); return s }

// outcomesOK fails when a batch op reports a per-id code.
func outcomesOK(t *testing.T, result map[string]any) {
	t.Helper()
	for _, o := range list(result["outcomes"]) {
		if row, ok := o.(map[string]any); ok && row["code"] != nil {
			t.Errorf("outcome %v", row)
		}
	}
}

func TestLive(t *testing.T) {
	path := os.Getenv("PROTON_LIVE_SESSION")
	if path == "" {
		t.Skip("PROTON_LIVE_SESSION is not set; see " + runbook)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &liveClient{t: t, path: path}
	if err := json.Unmarshal(data, &c.sess); err != nil {
		t.Fatalf("%s is not a session object: %v", path, err)
	}
	// A saved login reply wraps the session; accept either shape.
	if inner, ok := c.sess["session"].(map[string]any); ok {
		c.sess = inner
	}
	login := str(c.sess["login"])
	peer := os.Getenv("PROTON_LIVE_PEER")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	var inbox []any
	var sample map[string]any
	var eventID string

	t.Run("sync", func(t *testing.T) {
		c.t = t
		r := c.must("sync", map[string]any{"folder": "0", "limit": 25})
		inbox = list(r["messages"])
		eventID = str(r["event_id"])
		t.Logf("folders=%d inbox messages=%d exists=%v", len(list(r["folders"])), len(inbox), r["exists"])
		if len(inbox) > 0 {
			sample, _ = inbox[0].(map[string]any)
		}
	})

	t.Run("events", func(t *testing.T) {
		c.t = t
		if eventID == "" {
			t.Skip("sync returned no event_id")
		}
		r := c.must("events", map[string]any{"since": eventID})
		t.Logf("refresh=%v more=%v mail_changed=%d", r["refresh"], r["more"], len(list(r["mail_changed"])))
	})

	t.Run("message", func(t *testing.T) {
		c.t = t
		if sample == nil {
			t.Skip("inbox is empty")
		}
		r := c.must("message", map[string]any{"id": sample["id"]})
		t.Logf("result keys: %v", keysOf(r))
	})

	search := func(name string, fields map[string]any) {
		t.Run("search/"+name, func(t *testing.T) {
			c.t = t
			fields["limit"] = 50
			r, code := c.call("search", fields)
			if code != "" {
				t.Fatalf("search failed with %q", code)
			}
			// What the live server matched is the question; log it, assert nothing.
			t.Logf("criteria %v -> %d messages, next_cursor=%v", describe(fields), len(list(r["messages"])), r["next_cursor"])
		})
	}
	sender, _ := sample["sender"].(map[string]any)
	recipient, _ := sample["recipient"].(map[string]any)
	search("Keyword", map[string]any{"keyword": "the"})
	search("From", map[string]any{"sender": firstNonEmpty(str(sender["address"]), login)})
	search("Recipients", map[string]any{"recipient": firstNonEmpty(str(recipient["address"]), login)})
	now := time.Now()
	search("Begin", map[string]any{"after_ms": now.AddDate(0, -1, 0).UnixMilli()})
	search("End", map[string]any{"before_ms": now.AddDate(0, -1, 0).UnixMilli()})
	search("BeginEnd", map[string]any{"after_ms": now.AddDate(0, -2, 0).UnixMilli(), "before_ms": now.AddDate(0, -1, 0).UnixMilli()})
	search("Unread", map[string]any{"is_unread": true})
	search("Read", map[string]any{"is_unread": false})
	search("Starred", map[string]any{"is_starred": true})

	// Everything below touches only what this test creates.
	var draftID, labelID, folderID string
	t.Run("save_draft", func(t *testing.T) {
		c.t = t
		r := c.must("save_draft", map[string]any{
			"sender": login, "to": []map[string]string{{"name": "", "address": login}},
			"subject": "live-test draft " + suffix, "body_html": "<p>live test, safe to delete</p>",
		})
		draftID = str(r["id"])
		if draftID == "" {
			t.Fatal("no draft id")
		}
	})
	t.Cleanup(func() {
		c.t = t
		if draftID != "" {
			c.call("delete", map[string]any{"ids": []string{draftID}})
		}
	})

	t.Run("create_folder", func(t *testing.T) {
		c.t = t
		r := c.must("create_folder", map[string]any{"name": "live-test-label-" + suffix, "kind": "label"})
		labelID = str(r["folder"].(map[string]any)["id"])
		r = c.must("create_folder", map[string]any{"name": "live-test-folder-" + suffix, "kind": "folder"})
		folderID = str(r["folder"].(map[string]any)["id"])
	})
	t.Cleanup(func() {
		c.t = t
		for _, id := range []string{labelID, folderID} {
			if id != "" {
				c.call("delete_folder", map[string]any{"id": id})
			}
		}
	})

	t.Run("rename_folder", func(t *testing.T) {
		c.t = t
		if labelID == "" {
			t.Skip("no label created")
		}
		c.must("rename_folder", map[string]any{"id": labelID, "name": "live-test-renamed-" + suffix})
	})

	// The sync ids of the created draft are not needed; ops take the id.
	batch := func(name string, fields map[string]any) {
		t.Run(name, func(t *testing.T) {
			c.t = t
			if draftID == "" {
				t.Skip("no draft created")
			}
			fields["ids"] = []string{draftID}
			outcomesOK(t, c.must(name, fields))
		})
	}
	batch("mark_read", map[string]any{"is_read": true})
	batch("star", map[string]any{"is_starred": true})
	t.Run("label", func(t *testing.T) {
		c.t = t
		if draftID == "" || labelID == "" {
			t.Skip("no draft or label created")
		}
		outcomesOK(t, c.must("label", map[string]any{"ids": []string{draftID}, "label": labelID, "is_labelled": true}))
		outcomesOK(t, c.must("label", map[string]any{"ids": []string{draftID}, "label": labelID, "is_labelled": false}))
	})
	t.Run("move", func(t *testing.T) {
		c.t = t
		if draftID == "" || folderID == "" {
			t.Skip("no draft or folder created")
		}
		// Whether Proton lets a draft be filed is itself a finding: log it.
		r, code := c.call("move", map[string]any{"ids": []string{draftID}, "destination": folderID})
		t.Logf("move of a draft: code=%q result=%v", code, r)
	})

	t.Run("send", func(t *testing.T) {
		c.t = t
		if peer == "" {
			t.Skip("PROTON_LIVE_PEER is not set")
		}
		r := c.must("send", map[string]any{
			"sender": login, "to": []map[string]string{{"name": "", "address": peer}},
			"subject": "live-test " + suffix, "body_html": "<p>live test</p>",
			"delivery": "ordinary", "ordinary_confirmed": true,
		})
		t.Logf("sent: internal=%v external=%v", r["internal_recipients"], r["external_recipients"])
		if id := str(r["sent_mail"]); id != "" {
			c.call("delete", map[string]any{"ids": []string{id}})
		}
	})

	t.Run("delete", func(t *testing.T) {
		c.t = t
		if draftID == "" {
			t.Skip("no draft created")
		}
		outcomesOK(t, c.must("delete", map[string]any{"ids": []string{draftID}}))
		draftID = ""
	})
	t.Run("delete_folder", func(t *testing.T) {
		c.t = t
		for _, id := range []string{labelID, folderID} {
			if id != "" {
				c.must("delete_folder", map[string]any{"id": id})
			}
		}
		labelID, folderID = "", ""
	})

	t.Run("empty_folder", func(t *testing.T) {
		c.t = t
		if os.Getenv("PROTON_LIVE_EMPTY_TRASH") != "1" {
			t.Skip("empties the whole Trash for good; set PROTON_LIVE_EMPTY_TRASH=1 on a throwaway account")
		}
		r := c.must("empty_folder", map[string]any{"folder": "3"})
		t.Logf("deleted=%v more=%v", r["deleted"], r["more"])
	})

	t.Run("contacts_sync", func(t *testing.T) {
		c.t = t
		r := c.must("contacts_sync", map[string]any{})
		contactsEventID := str(r["event_id"])
		t.Logf("contacts=%d total=%v next_cursor=%v", len(list(r["contacts"])), r["total"], r["next_cursor"])
		if contactsEventID != "" {
			cr := c.must("contacts_sync", map[string]any{"since": contactsEventID})
			ch, _ := cr["changes"].(map[string]any)
			t.Logf("since: refresh=%v more=%v updated=%d deleted=%d",
				ch["refresh"], ch["more"], len(list(ch["updated"])), len(list(ch["deleted"])))
		}
	})

	var contactID string
	t.Run("contact_save", func(t *testing.T) {
		c.t = t
		vcard := fmt.Sprintf("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:live-test-%s\r\nEMAIL:live-test-%s@example.invalid\r\nEND:VCARD", suffix, suffix)
		r := c.must("contact_save", map[string]any{"vcard": vcard})
		contact, _ := r["contact"].(map[string]any)
		contactID = str(contact["id"])
		if contactID == "" {
			t.Fatal("no contact id")
		}
		savedVCard := str(contact["vcard"])
		if savedVCard == "" {
			t.Fatal("no contact vcard")
		}
		updatedVCard := strings.Replace(savedVCard, "FN:live-test-"+suffix, "FN:live-test-updated-"+suffix, 1)
		updated := c.must("contact_save", map[string]any{"id": contactID, "vcard": updatedVCard})
		updatedContact, _ := updated["contact"].(map[string]any)
		t.Logf("created signature=%v updated signature=%v", contact["signature"], updatedContact["signature"])
	})
	t.Cleanup(func() {
		c.t = t
		if contactID != "" {
			c.call("contact_delete", map[string]any{"ids": []string{contactID}})
		}
	})
	t.Run("contact_delete", func(t *testing.T) {
		c.t = t
		if contactID == "" {
			t.Skip("no contact created")
		}
		outcomesOK(t, c.must("contact_delete", map[string]any{"ids": []string{contactID}}))
		contactID = ""
	})

	var calendarID string
	t.Run("calendars", func(t *testing.T) {
		c.t = t
		r := c.must("calendars", map[string]any{})
		cals := list(r["calendars"])
		var summary []string
		for _, raw := range cals {
			cal, _ := raw.(map[string]any)
			avail, _ := cal["is_available"].(bool)
			summary = append(summary, fmt.Sprintf("%s(available=%v)", str(cal["kind"]), avail))
			if avail && calendarID == "" {
				calendarID = str(cal["id"])
			}
		}
		t.Logf("calendars=%d [%s]", len(cals), strings.Join(summary, ", "))
	})

	t.Run("calendar_events", func(t *testing.T) {
		c.t = t
		if calendarID == "" {
			t.Skip("no available calendar")
		}
		r := c.must("calendar_events", map[string]any{
			"calendar": calendarID,
			"start_ms": now.AddDate(0, 0, -30).UnixMilli(),
			"end_ms":   now.AddDate(0, 0, 30).UnixMilli(),
		})
		calEventID := str(r["event_id"])
		t.Logf("events=%d next_cursor=%v", len(list(r["events"])), r["next_cursor"])
		if calEventID != "" {
			cr := c.must("calendar_events", map[string]any{
				"calendar": calendarID,
				"since":    calEventID,
			})
			ch, _ := cr["changes"].(map[string]any)
			t.Logf("since: refresh=%v more=%v updated=%d deleted=%d",
				ch["refresh"], ch["more"], len(list(ch["updated"])), len(list(ch["deleted"])))
		}
	})

	t.Run("login", func(t *testing.T) {
		t.Skip("login needs the password and meets the CAPTCHA; use cmd/proton-live-login (" + runbook + ")")
	})

	// Last: it ends the session.
	t.Run("revoke", func(t *testing.T) {
		c.t = t
		if os.Getenv("PROTON_LIVE_REVOKE") != "1" {
			t.Skip("ends the saved session; set PROTON_LIVE_REVOKE=1 to verify it")
		}
		c.must("revoke", map[string]any{})
	})
}

func keysOf(m map[string]any) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// describe names the criteria without echoing addresses into the log.
func describe(fields map[string]any) string {
	var names []string
	for k := range fields {
		if k != "limit" {
			names = append(names, k)
		}
	}
	return strings.Join(names, ",")
}
