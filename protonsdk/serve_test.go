package protonsdk

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	proton "github.com/ProtonMail/go-proton-api"
)

// serving is one helper run in serve mode, fed a line at a time.
type serving struct {
	t       *testing.T
	stdin   *io.PipeWriter
	replies *bufio.Reader
	done    chan struct{}
}

func startServing(t *testing.T) *serving {
	t.Helper()
	stdin, requests := io.Pipe()
	replies, stdout := io.Pipe()
	s := &serving{t: t, stdin: requests, replies: bufio.NewReader(replies), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer stdout.Close()
		Serve(stdin, stdout)
	}()
	t.Cleanup(func() {
		requests.Close()
		replies.Close()
		<-s.done
	})
	got := result(t, s.line(`{"version":1,"op":"serve"}`))
	if len(got) != 1 || got["serving"] != true {
		t.Fatalf("handshake = %v", got)
	}
	return s
}

func (s *serving) line(line string) map[string]any {
	s.t.Helper()
	if _, err := io.WriteString(s.stdin, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
	raw, err := s.replies.ReadBytes('\n')
	if err != nil {
		s.t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		s.t.Fatalf("reply is not JSON: %v", err)
	}
	return reply
}

func (s *serving) call(request map[string]any) map[string]any {
	s.t.Helper()
	request["version"] = ProtocolVersion
	raw, err := json.Marshal(request)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.line(string(raw))
}

// countResumes counts the user fetches, one per session whose keys are
// unlocked.
func countResumes(f *fixture) *atomic.Int32 {
	count := &atomic.Int32{}
	f.setIntercept(func(_ http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/core/v4/users" {
			count.Add(1)
		}
		return false
	})
	return count
}

// servingAlice is a serve run, a session, and a request that needs the keys.
func servingAlice(t *testing.T) (*fixture, *serving, map[string]any, func() map[string]any) {
	t.Helper()
	f := newFixture(t)
	f.user("alice")
	id := f.account("alice").deliver(t, "hello", "one", false)
	session := loginAs(t, "alice")
	s := startServing(t)
	read := func() map[string]any {
		return s.call(map[string]any{"op": "message", "session": session, "id": id})
	}
	return f, s, session, read
}

func TestServeAnswersInOrderAndReusesTheSession(t *testing.T) {
	f, s, session, read := servingAlice(t)
	resumes := countResumes(f)
	result(t, read())
	listed := result(t, s.call(map[string]any{"op": "sync", "session": session, "limit": 1}))
	if len(listed["messages"].([]any)) != 1 {
		t.Fatalf("second reply is not the sync: %v", listed)
	}
	result(t, read())
	if got := resumes.Load(); got != 1 {
		t.Fatalf("user fetched %d times, want 1", got)
	}
}

func TestServeForgetsTheSessionAfterAFailure(t *testing.T) {
	cases := map[string]string{
		"refused request": `{"version":1,"op":"nope"}`,
		"blank line":      ``,
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			f, s, _, read := servingAlice(t)
			resumes := countResumes(f)
			result(t, read())
			if got := errorCode(t, s.line(line)); got != "invalid_request" {
				t.Fatalf("code = %q", got)
			}
			result(t, read())
			if got := resumes.Load(); got != 2 {
				t.Fatalf("user fetched %d times, want 2", got)
			}
		})
	}
}

func TestServeForgetsTheSessionAfterItsTime(t *testing.T) {
	previous := sessionReuse
	sessionReuse = 0
	t.Cleanup(func() { sessionReuse = previous })
	f, _, _, read := servingAlice(t)
	resumes := countResumes(f)
	result(t, read())
	result(t, read())
	if got := resumes.Load(); got != 2 {
		t.Fatalf("user fetched %d times, want 2", got)
	}
}

func TestServeDoesNotReuseForADifferentSession(t *testing.T) {
	f, s, _, read := servingAlice(t)
	result(t, read())
	other := loginAs(t, "alice")
	listed := result(t, s.call(map[string]any{"op": "sync", "session": other, "limit": 1}))
	if got := listed["session"].(map[string]any)["uid"]; got != other["uid"] {
		t.Fatalf("reply carries session %v, want %v", got, other["uid"])
	}
	// The new session stays; the first one is resumed again.
	resumes := countResumes(f)
	result(t, read())
	if got := resumes.Load(); got != 1 {
		t.Fatalf("user fetched %d times, want 1", got)
	}
}

func TestServeHandsBackRotatedTokensAcrossRequests(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	f.srv.SetAuthLife(time.Second)
	session := loginAs(t, "alice")
	s := startServing(t)
	for range 2 {
		time.Sleep(1500 * time.Millisecond)
		got := result(t, s.call(map[string]any{"op": "sync", "session": session, "limit": 1}))
		rotated := got["session"].(map[string]any)
		if rotated["refresh_token"] == session["refresh_token"] {
			t.Fatal("the reply still carries the pre-refresh tokens")
		}
		session = rotated
	}
	time.Sleep(1500 * time.Millisecond)
	reply := s.call(map[string]any{"op": "sync", "session": session, "folder": "bm9wZQ==", "limit": 1})
	if errorCode(t, reply) != "folder_not_found" {
		t.Fatalf("reply = %v", reply)
	}
	failed := reply["error"].(map[string]any)["session"].(map[string]any)
	if failed["refresh_token"] == session["refresh_token"] {
		t.Fatal("the error reply dropped the rotated session")
	}
	result(t, s.call(map[string]any{"op": "sync", "session": failed, "limit": 1}))
}

func TestServeRefusesAnOversizeLineAndCarriesOn(t *testing.T) {
	s := startServing(t)
	// Just over, so that the newline is read with the line, and far over, so
	// that the rest has to be skipped.
	for _, excess := range []int{10, 100_000} {
		if got := errorCode(t, s.line(strings.Repeat("x", MaxRequestBytes+excess))); got != "invalid_request" {
			t.Fatalf("code = %q", got)
		}
		if got := errorCode(t, s.line(`{"version":2,"op":"sync"}`)); got != "unsupported_version" {
			t.Fatalf("code = %q", got)
		}
	}
}

// Only a newline-terminated serve line starts serve mode; everything else is
// one request up to EOF, as before.
func TestServeKeepsOneShotRuns(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"one line":          {"{\"version\":2,\"op\":\"login\"}\n", "unsupported_version"},
		"several lines":     {"{\n\"version\": 2,\n\"op\": \"login\"\n}\n", "unsupported_version"},
		"serve without LF":  {`{"version":1,"op":"serve"}`, "invalid_request"},
		"unknown field":     {"{\"version\":1,\"op\":\"serve\",\"x\":1}\n", "invalid_request"},
		"other version":     {"{\"version\":2,\"op\":\"serve\"}\n", "unsupported_version"},
		"two lines of JSON": {"{\"version\":1,\"op\":\"login\"}\n{}\n", "invalid_request"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			Serve(strings.NewReader(tc.in), &out)
			want := `{"version":1,"error":{"code":"` + tc.want + `"}}` + "\n"
			if out.String() != want {
				t.Fatalf("Serve(%q) = %q, want %q", tc.in, out.String(), want)
			}
		})
	}
}

// captureBodies records the JSON bodies of the requests match picks, in
// order.
func captureBodies(t *testing.T, f *fixture, match func(*http.Request) bool) func() []map[string]any {
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	f.setIntercept(func(_ http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter)) bool {
		if match(r) {
			raw, err := io.ReadAll(r.Body)
			var body map[string]any
			if err == nil {
				err = json.Unmarshal(raw, &body)
			}
			if err != nil {
				t.Errorf("request body: %v", err)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
		}
		return false
	})
	return func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(bodies)
	}
}

func TestServeKeepsAReplyToToItsOwnDraft(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	session := loginAs(t, "alice")
	s := startServing(t)
	drafts := captureBodies(t, f, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == draftsPath && r.Header.Get("X-HTTP-Method-Override") == ""
	})
	steps := []struct{ op, replyTo string }{
		{"send", "one@proton.local"},
		{"send", ""},
		{"send", "two@proton.local"},
		{"save_draft", ""},
		{"save_draft", "three@proton.local"},
		{"send", ""},
	}
	for _, step := range steps {
		replyTos := []map[string]any{}
		if step.replyTo != "" {
			replyTos = to(step.replyTo)
		}
		request := sendRequest(session, to("dave@example.com"), map[string]any{"reply_tos": replyTos})
		if step.op == "save_draft" {
			request["op"] = step.op
			delete(request, "delivery")
			delete(request, "ordinary_confirmed")
		}
		session = result(t, s.call(request))["session"].(map[string]any)
	}
	got := drafts()
	if len(got) != len(steps) {
		t.Fatalf("%d drafts created, want %d", len(got), len(steps))
	}
	for i, step := range steps {
		var addresses []string
		rows, _ := got[i]["Message"].(map[string]any)["ReplyTos"].([]any)
		for _, row := range rows {
			addresses = append(addresses, row.(map[string]any)["Address"].(string))
		}
		if strings.Join(addresses, ",") != step.replyTo {
			t.Errorf("draft %d (%s): Reply-To = %v, want %q", i, step.op, addresses, step.replyTo)
		}
	}
}

func TestServeKeepsSearchCriteriaToTheSearch(t *testing.T) {
	f, s, session, _ := servingAlice(t)
	listings := captureBodies(t, f, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == draftsPath && r.Header.Get("X-HTTP-Method-Override") == http.MethodGet
	})
	// listed runs one request and returns the listings it made.
	listed := func(request map[string]any) []map[string]any {
		before := len(listings())
		request["session"] = session
		result(t, s.call(request))
		made := listings()[before:]
		if len(made) == 0 {
			t.Fatalf("%v made no listing", request["op"])
		}
		return made
	}
	listed(map[string]any{"op": "search", "limit": 10, "subject": "hello", "sender": "ada"})
	later := listed(map[string]any{"op": "sync", "limit": 1})
	later = append(later, listed(map[string]any{"op": "empty_folder", "folder": proton.TrashLabel})...)
	for _, body := range later {
		if body["Keyword"] != nil || body["From"] != nil {
			t.Errorf("a later listing carries the search: %v", body)
		}
	}
	for _, body := range listed(map[string]any{"op": "search", "limit": 10, "recipient": "bob"}) {
		if body["Recipients"] != "bob" || body["Keyword"] != nil || body["From"] != nil {
			t.Errorf("the second search sends %v", body)
		}
	}
}

// A kept client would hold a hook for the rest of its life, so the only
// hooks are the ones addHooks installs, which act on a request's context.
func TestClientHooksAreInstalledOnlyByAddHooks(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file == "api.go" || strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(source, []byte("RequestHook(")) {
			t.Errorf("%s installs a client hook; scope it to the request's context instead", file)
		}
	}
}

func TestServeDropsTheSessionAfterRevoke(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	id := f.account("alice").deliver(t, "hello", "one", false)
	session := loginAs(t, "alice")
	kept := &sessionCache{}
	defer kept.drop()
	request := func(fields map[string]any) {
		fields["version"], fields["session"] = ProtocolVersion, session
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err := json.Unmarshal(kept.request(raw), &reply); err != nil {
			t.Fatal(err)
		}
		result(t, reply)
	}
	request(map[string]any{"op": "message", "id": id})
	if kept.session == nil || kept.session.keys == nil {
		t.Fatal("the session and its keys were not kept")
	}
	request(map[string]any{"op": "revoke"})
	if kept.session != nil {
		t.Fatal("the session outlived its revoke")
	}
}
