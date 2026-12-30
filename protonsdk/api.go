package protonsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"

	proton "github.com/ProtonMail/go-proton-api"
	"github.com/go-resty/resty/v2"
)

// go-proton-api has no call for some requests Proton's web client makes (the
// contact export, a calendar's bootstrap, its change log) and drops fields
// of others (the contacts in an event, a calendar event's recurrence). Its
// two public request hooks fill the gap: one points a request at another
// path or changes what it sends, the other reads the reply it received.
// Authentication, the token refresh, retries, the client identification and
// the errors stay the library's own.
//
// A hook cannot be removed and serve mode keeps a client for many requests,
// so these two are the only ones, and each acts only on what the context of
// a request carries.

type (
	routeKey    struct{}
	editKey     struct{}
	responseKey struct{}
)

// edit changes a request before it is sent, once per attempt.
type edit func(*resty.Request) error

// withEdit applies change to the requests made under the context.
func withEdit(ctx context.Context, change edit) context.Context {
	return context.WithValue(ctx, editKey{}, change)
}

// route is where a request goes instead of the path the library gave it.
type route struct {
	path  string
	query url.Values
}

// responses collects the bodies of the successful replies to the requests
// made under one context, in order.
type responses struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (r *responses) add(body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, body)
}

// last is the newest body, nil when no request succeeded.
func (r *responses) last() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bodies) == 0 {
		return nil
	}
	return r.bodies[len(r.bodies)-1]
}

// all is every body, one for each request that succeeded.
func (r *responses) all() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.bodies)
}

func watchResponses(ctx context.Context) (context.Context, *responses) {
	seen := &responses{}
	return context.WithValue(ctx, responseKey{}, seen), seen
}

// addHooks installs the two hooks; a request whose context carries none of
// their values is left as it is.
func addHooks(client *proton.Client) {
	client.AddPreRequestHook(func(_ *resty.Client, request *resty.Request) error {
		if to, ok := request.Context().Value(routeKey{}).(route); ok {
			request.URL = to.path
			request.QueryParam = to.query
		}
		if change, ok := request.Context().Value(editKey{}).(edit); ok {
			return change(request)
		}
		return nil
	})
	client.AddPostRequestHook(func(_ *resty.Client, response *resty.Response) error {
		if seen, ok := response.Request.Context().Value(responseKey{}).(*responses); ok && response.IsSuccess() {
			seen.add(response.Body())
		}
		return nil
	})
}

var errUnexpectedReply = errors.New("the server's reply does not have the expected shape")

// get makes an authenticated GET of path and decodes the reply into target.
// The library's own GetCalendar carries the request; nothing of what it
// decodes is used.
func (s *apiSession) get(ctx context.Context, path string, query url.Values, target any) error {
	if query == nil {
		query = url.Values{}
	}
	ctx, seen := watchResponses(context.WithValue(ctx, routeKey{}, route{path: path, query: query}))
	if _, err := s.client.GetCalendar(ctx, "-"); err != nil {
		return err
	}
	if json.Unmarshal(seen.last(), target) != nil {
		return errUnexpectedReply
	}
	return nil
}

// codeNotExists is Proton's code for an object that does not exist.
const codeNotExists proton.Code = 2501

// notFound reports whether the server does not have the object a request
// named. Any other refusal must not pass for a deletion.
func notFound(err error) bool {
	var apiErr *proton.APIError
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound ||
		(apiErr.Status == http.StatusUnprocessableEntity && apiErr.Code == codeNotExists))
}
