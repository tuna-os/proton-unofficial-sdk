// Command proton-live-login signs in to a Proton account by hand and saves
// the resulting session for the live tests (docs/live-testing.md). It
// relays Proton's human-verification challenge to a person: the CAPTCHA is
// solved by that person in a desktop browser, never by this program.
//
//	go run ./cmd/proton-live-login -out session.json
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/tuna-os/proton-unofficial-sdk/protonsdk"
)

type reply struct {
	Result struct {
		Session json.RawMessage `json:"session"`
	} `json:"result"`
	Error *struct {
		Code string `json:"code"`
		HV   *struct {
			Token   string   `json:"token"`
			Methods []string `json:"methods"`
		} `json:"hv"`
	} `json:"error"`
}

func main() {
	out := flag.String("out", "session.json", "file to write the session to (mode 0600)")
	flag.Parse()
	in := bufio.NewReader(os.Stdin)

	email := ask(in, "Email: ", false)
	password := ask(in, "Password: ", true)
	totp := ask(in, "TOTP code (blank if none): ", false)
	mailbox := ask(in, "Mailbox password (blank unless two-password mode): ", true)

	request := map[string]any{"version": protonsdk.ProtocolVersion, "op": "login", "email": email, "password": password}
	if totp != "" {
		request["totp"] = totp
	}
	if mailbox != "" {
		request["mailbox_password"] = mailbox
	}

	for attempt := 0; ; attempt++ {
		r := send(request)
		switch {
		case r.Error == nil:
			if err := os.WriteFile(*out, r.Result.Session, 0o600); err != nil {
				fatal(err.Error())
			}
			// WriteFile keeps the mode of an existing file.
			_ = os.Chmod(*out, 0o600)
			fmt.Fprintf(os.Stderr, "Session written to %s (mode 0600). Do not commit it.\n", *out)
			return
		case r.Error.Code == "human_verification_required" && r.Error.HV != nil && attempt < 3:
			solve(in, r.Error.HV.Token, r.Error.HV.Methods)
			request["hv_token"] = r.Error.HV.Token
			request["hv_type"] = "captcha"
		default:
			fatal("login failed: " + r.Error.Code)
		}
	}
}

// solve prints the challenge and waits for the person to finish it. The
// page is opened without embed=true, so in a browser it redeems the CAPTCHA
// itself and the original challenge token is what login then presents
// (README, "Human verification").
func solve(in *bufio.Reader, token string, methods []string) {
	link := "https://verify.proton.me/?methods=" + url.QueryEscape(strings.Join(methods, ",")) +
		"&token=" + url.QueryEscape(token)
	fmt.Fprintf(os.Stderr, "\nProton wants human verification.\n"+
		"1. Open this in a desktop browser and solve the CAPTCHA:\n\n   %s\n\n"+
		"2. When the page reports success, come back here.\n", link)
	ask(in, "Press Enter once solved: ", false)
}

func send(request map[string]any) reply {
	raw, err := json.Marshal(request)
	if err != nil {
		fatal(err.Error())
	}
	var r reply
	if err := json.Unmarshal(protonsdk.RequestBytes(raw), &r); err != nil {
		fatal("unreadable reply")
	}
	return r
}

// ask reads one line from stdin. Secrets are read with the terminal echo
// off, via stty; where that is not possible the input is simply echoed.
func ask(in *bufio.Reader, prompt string, secret bool) string {
	fmt.Fprint(os.Stderr, prompt)
	if secret {
		stty("-echo")
		defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
	}
	line, _ := in.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

func stty(arg string) {
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

func fatal(message string) {
	fmt.Fprintln(os.Stderr, message)
	os.Exit(1)
}
