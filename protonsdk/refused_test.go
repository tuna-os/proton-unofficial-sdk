package protonsdk

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	proton "github.com/ProtonMail/go-proton-api"
)

// refuse answers message mutations as the real API may: a successful reply
// that refuses some ids inside it. The test server never does.
func (f *fixture) refuse(refused string) {
	f.setIntercept(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		action, ok := strings.CutPrefix(r.URL.Path, "/mail/v4/messages/")
		if !ok || r.Method != http.MethodPut || (action != "read" && action != "unread" && action != "delete") {
			return false
		}
		var request proton.MessageActionReq
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			f.t.Errorf("%s body: %v", action, err)
		}
		replies := []any{}
		for _, id := range request.IDs {
			code := proton.SuccessCode
			if id == refused {
				code = codeNotExists
			}
			replies = append(replies, map[string]any{"ID": id, "Response": map[string]any{"Code": code}})
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"Code": 1001, "Responses": replies}); err != nil {
			f.t.Error(err)
		}
		return true
	})
}

func TestIDsRefusedInASuccessfulReplyAreReported(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	alice := f.account("alice")
	session := loginAs(t, "alice")
	f.refuse("abc")

	want := []any{
		map[string]any{"id": "def", "code": nil},
		map[string]any{"id": "abc", "code": "request_failed"},
	}
	for name, request := range map[string]map[string]any{
		"read":   {"op": "mark_read", "is_read": true},
		"unread": {"op": "mark_read", "is_read": false},
		"delete": {"op": "delete"},
	} {
		request["session"] = session
		request["ids"] = []string{"def", "abc"}
		if got := result(t, call(t, request))["outcomes"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s outcomes = %v", name, got)
		}
	}

	draft := func(extra map[string]any) map[string]any {
		request := map[string]any{
			"op": "save_draft", "session": session, "sender": alice.address.Email,
			"subject": "s", "body_html": "b",
		}
		for key, value := range extra {
			request[key] = value
		}
		return result(t, call(t, request))
	}
	first := draft(nil)["id"].(string)
	f.refuse(first)
	if got := draft(map[string]any{"replaces": first}); got["replaced"] != false {
		t.Errorf("replaced = %v for a draft the server kept", got["replaced"])
	}

	trashed := alice.deliver(t, "kept", "body", true)
	result(t, call(t, map[string]any{"op": "move", "session": session, "ids": []string{trashed}, "destination": proton.TrashLabel}))
	f.refuse(trashed)
	if code := errorCode(t, call(t, map[string]any{"op": "empty_folder", "session": session, "folder": proton.TrashLabel})); code != "request_failed" {
		t.Errorf("empty_folder over a refused id: %q", code)
	}
}
