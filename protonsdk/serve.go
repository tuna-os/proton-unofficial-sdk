package protonsdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// sessionReuse bounds how long serve mode keeps a resumed session, counted
// from the resume (the Tuta helper's figure).
var sessionReuse = 10 * time.Minute

// Serve is the helper's framing. Normally one request is read from stdin up
// to EOF and one reply line written to stdout. When the first line is a
// newline-terminated serve request, every following line is a request, each
// answered by one reply line in order, until stdin closes.
func Serve(stdin io.Reader, stdout io.Writer) {
	reader := bufio.NewReader(stdin)
	input, err := readLine(reader)
	switch {
	case err == nil && isServe(input):
		serveLines(reader, stdout)
		return
	case err == nil || errors.Is(err, bufio.ErrBufferFull):
		var rest []byte
		rest, err = io.ReadAll(io.LimitReader(reader, int64(MaxRequestBytes+1-len(input))))
		input = append(input, rest...)
	case errors.Is(err, io.EOF):
		err = nil
	}
	if err != nil {
		write(stdout, failure("invalid_request"))
		return
	}
	stdout.Write(append(RequestBytes(input), '\n'))
}

// readLine reads through the next newline, which the result keeps. It stops
// short, with bufio.ErrBufferFull, once an unfinished line is too long to be
// a request.
func readLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) || len(line) > MaxRequestBytes+1 {
			return line, err
		}
	}
}

// isServe reports whether line asks for serve mode. A session on it is
// accepted and not used: every request brings its own.
func isServe(line []byte) bool {
	var params struct {
		envelopeFields
		sessionRequest
	}
	return len(line) <= MaxRequestBytes && decodeStrict(line, &params) &&
		params.Version == ProtocolVersion && params.Op == "serve"
}

// serveLines answers the handshake, then one request per line.
func serveLines(reader *bufio.Reader, stdout io.Writer) {
	silenceLibraries()
	kept := &sessionCache{}
	defer kept.drop()
	reply := encode(success(map[string]any{"serving": true}))
	for {
		if _, err := stdout.Write(append(reply, '\n')); err != nil {
			return
		}
		line, err := readLine(reader)
		// The rest of an oversize line is skipped; what was read of it is
		// refused for its size.
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
		// The last request may end at EOF instead of a newline.
		if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
			return
		}
		reply = kept.request(bytes.TrimSuffix(line, []byte("\n")))
	}
}

// sessionCache holds the one session serve mode reuses between requests,
// with its unlocked keys. Requests run one at a time, so it has no lock.
type sessionCache struct {
	session *apiSession
	expires time.Time
}

type sessionCacheKey struct{}

// request runs one request that may reuse the kept session. The session is
// forgotten after a failure, and once it has ended.
func (c *sessionCache) request(raw []byte) []byte {
	if len(raw) > MaxRequestBytes {
		c.drop()
		return encode(failure("invalid_request"))
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), sessionCacheKey{}, c), operationTimeout)
	defer cancel()
	raw = bytes.TrimSpace(raw)
	reply := dispatch(ctx, raw)
	var done request
	if reply.Error != nil || (c.session != nil && c.session.wasDeauthed()) ||
		(json.Unmarshal(raw, &done) == nil && done.Op == "revoke") {
		c.drop()
	}
	return encode(reply)
}

func (c *sessionCache) drop() {
	if c.session != nil {
		c.session.kept = false
		c.session.close()
		c.session = nil
	}
}

// resumeFor is resume, except in serve mode: there the kept session is
// reused while it is young and is the very one the request carries, rotated
// tokens included, and a newly resumed one is kept.
func resumeFor(ctx context.Context, payload sessionPayload) *apiSession {
	c, ok := ctx.Value(sessionCacheKey{}).(*sessionCache)
	if !ok {
		return resume(payload)
	}
	if c.session != nil && time.Now().Before(c.expires) && *c.session.current() == payload {
		return c.session
	}
	c.drop()
	c.session, c.expires = resume(payload), time.Now().Add(sessionReuse)
	c.session.kept = true
	return c.session
}
