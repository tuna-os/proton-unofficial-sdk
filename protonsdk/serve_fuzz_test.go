package protonsdk

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

// The targets stop at the framing helpers: dispatch can reach the network.
func FuzzServeFraming(f *testing.F) {
	for _, seed := range []string{
		"", "\n",
		`{"version":1,"op":"serve"}` + "\n",
		`{"version":1,"op":"serve"}` + "\n" + `{"version":1,"op":"sync"}`,
		`{"version":1,"op":"serve"}{}` + "\n",
		"unterminated final line",
		"a line longer than the smallest bufio buffer\nshort\n",
		"\x00\xff\xfe\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		// The smallest buffer, so that a line takes several reads.
		reader := bufio.NewReaderSize(bytes.NewReader(input), 16)
		rest := input
		for {
			line, err := readLine(reader)
			if !bytes.HasPrefix(rest, line) {
				t.Fatalf("readLine = %q, not the start of %q", line, rest)
			}
			rest = rest[len(line):]
			checkIsServe(t, line)
			if err == nil {
				if bytes.IndexByte(line, '\n') != len(line)-1 || len(line) == 0 {
					t.Fatalf("line %q does not end in its only newline", line)
				}
				continue
			}
			if !errors.Is(err, io.EOF) || len(rest) != 0 || bytes.IndexByte(line, '\n') >= 0 {
				t.Fatalf("readLine = %q, %v with %q left", line, err, rest)
			}
			break
		}
		checkIsServe(t, input)
	})
}

// checkIsServe fails if isServe accepts anything but a version 1 serve
// request.
func checkIsServe(t *testing.T, line []byte) {
	t.Helper()
	if !isServe(line) {
		return
	}
	var got struct {
		Version int    `json:"version"`
		Op      string `json:"op"`
	}
	if err := json.Unmarshal(line, &got); err != nil || got.Version != ProtocolVersion || got.Op != "serve" {
		t.Fatalf("isServe accepted %q (%v)", line, err)
	}
}

// An ordinary test: a seed this long would slow the fuzzer to a crawl.
func TestReadLineStopsAnOversizeLine(t *testing.T) {
	reader := bufio.NewReader(bytes.NewReader(bytes.Repeat([]byte("x"), MaxRequestBytes+2*bufio.MaxScanTokenSize)))
	line, err := readLine(reader)
	if !errors.Is(err, bufio.ErrBufferFull) {
		t.Fatalf("err = %v, want %v", err, bufio.ErrBufferFull)
	}
	if len(line) <= MaxRequestBytes+1 || len(line) > MaxRequestBytes+1+reader.Size() {
		t.Fatalf("len = %d", len(line))
	}
}
