package protonsdk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	proton "github.com/ProtonMail/go-proton-api"
)

// totpGate rewrites the auth reply to demand TOTP, answers POST /auth/v4/2fa
// itself and records every DELETE /auth/v4 (the abandon cleanup).
type totpGate struct {
	mu        sync.Mutex
	twoFACall int
	deletes   int
	// handle answers the 2fa request; nil accepts the code "123456" only.
	handle func(w http.ResponseWriter, r *http.Request)
}

func (g *totpGate) intercept(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter)) bool {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/auth/v4":
		recorder := httptest.NewRecorder()
		forward(recorder)
		var auth map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &auth); err != nil {
			w.WriteHeader(recorder.Code)
			_, _ = w.Write(recorder.Body.Bytes())
			return true
		}
		auth["2FA"] = map[string]any{"Enabled": int(proton.HasTOTP)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(recorder.Code)
		_ = json.NewEncoder(w).Encode(auth)
		return true
	case r.Method == http.MethodPost && r.URL.Path == "/auth/v4/2fa":
		g.mu.Lock()
		g.twoFACall++
		g.mu.Unlock()
		if g.handle != nil {
			g.handle(w, r)
			return true
		}
		var body struct{ TwoFactorCode string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body.TwoFactorCode != "123456" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"Code":8002,"Error":"Incorrect login credentials"}`))
			return true
		}
		_, _ = w.Write([]byte(`{"Code":1000}`))
		return true
	case r.Method == http.MethodDelete && r.URL.Path == "/auth/v4":
		g.mu.Lock()
		g.deletes++
		g.mu.Unlock()
	}
	return false
}

func (g *totpGate) counts() (twoFA, deletes int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.twoFACall, g.deletes
}

func TestLoginCompletesWithAValidTOTP(t *testing.T) {
	f := newFixture(t)
	f.user("alice")
	gate := &totpGate{}
	f.setIntercept(gate.intercept)
	reply := call(t, map[string]any{"op": "login", "email": "alice", "password": fixturePassword, "totp": "123456"})
	result, _ := reply["result"].(map[string]any)
	session, _ := result["session"].(map[string]any)
	if session == nil {
		t.Fatalf("no session in reply: %v", reply)
	}
	if value, _ := session["key_pass"].(string); value == "" {
		t.Error("session has no key_pass")
	}
	if twoFA, deletes := gate.counts(); twoFA != 1 || deletes != 0 {
		t.Errorf("2fa calls = %d, deletes = %d; want 1, 0", twoFA, deletes)
	}
}

func TestLoginTOTPFailuresAbandonTheSession(t *testing.T) {
	hangUp := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	cases := map[string]struct {
		totp   any
		handle func(http.ResponseWriter, *http.Request)
		code   string
		sent   int
	}{
		"missing":   {nil, nil, "second_factor_required", 0},
		"malformed": {"12ab56", nil, "invalid_totp", 0},
		"rejected":  {"654321", nil, "second_factor_failed", 1},
		"transport": {"123456", hangUp, "transport_failed", 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.user("alice")
			gate := &totpGate{handle: tc.handle}
			f.setIntercept(gate.intercept)
			reply := call(t, map[string]any{"op": "login", "email": "alice", "password": fixturePassword, "totp": tc.totp})
			if got := errorCode(t, reply); got != tc.code {
				t.Fatalf("code = %q, want %q", got, tc.code)
			}
			if twoFA, deletes := gate.counts(); twoFA < tc.sent || (tc.sent == 0 && twoFA != 0) || deletes != 1 {
				t.Errorf("2fa calls = %d (want %d), deletes = %d (want 1)", twoFA, tc.sent, deletes)
			}
		})
	}
}
