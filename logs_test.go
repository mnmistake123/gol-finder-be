package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v75"
	"github.com/stripe/stripe-go/v75/webhook"
)

type lines struct {
	sync.Mutex
	bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.Lock()
	defer l.Unlock()
	return l.Buffer.Write(p)
}

// next returns the lines written since the last call.
func (l *lines) next(t *testing.T) (found []map[string]any) {
	t.Helper()
	l.Lock()
	defer l.Unlock()
	for _, line := range strings.Split(strings.TrimSpace(l.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		found = append(found, entry)
	}
	l.Reset()
	return found
}

func readLogs(t *testing.T) *lines {
	real := logger
	t.Cleanup(func() { logger = real })
	written := &lines{}
	logger = newLogger(written)
	return written
}

func TestFailuresAreErrorsWithoutPersonalData(t *testing.T) {
	logs := readLogs(t)
	refused := &stripe.Error{HTTPStatusCode: 400, Type: "invalid_request_error", Code: "email_invalid",
		Msg: "Invalid email address: ana@example.com", RequestID: "req_1",
		PaymentIntent: &stripe.PaymentIntent{ClientSecret: "pi_secret"}}
	for _, c := range []struct {
		err      error
		severity string
		text     string
	}{
		{errors.New("no answer"), "ERROR", "no answer"},
		{fmt.Errorf("can't send to <ana.p+1@example.com>, retry"), "ERROR", "can't send to <[email]>, retry"},
		{refused, "ERROR", "Stripe 400 invalid_request_error email_invalid: Invalid email address: [email] (request req_1)"},
		{fmt.Errorf("reading: %w", context.Canceled), "WARNING", "reading: context canceled"},
		{nil, "ERROR", ""},
	} {
		logFailure("something failed", c.err, "match", "m1")
		got := logs.next(t)
		if len(got) != 1 || got[0]["severity"] != c.severity || got[0]["message"] != "something failed" ||
			got[0]["match"] != "m1" || got[0]["error"] != c.text {
			t.Errorf("%v: got %v", c.err, got)
		}
	}
	logEvent("booked")
	if got := logs.next(t); got[0]["severity"] != "INFO" {
		t.Errorf("got %v", got)
	}
}

// Needs the emulators, see spot_test.go.
func TestTheMoneyCanBeFollowed(t *testing.T) {
	w := newWorld(t, "1", 5*time.Hour)
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_test")
	realDeliver := deliver
	defer func() { deliver = realDeliver }()
	deliver = func(to, subject, page string) error { return errors.New("no such address: " + to) }
	logs := readLogs(t)

	secret := "Persona Secreta"
	for _, name := range []string{"ana", "leo", "noa"} {
		w.set("Users/"+w.id(name), map[string]interface{}{"name": secret, "email": name + "@example.com"})
	}
	expect := func(want ...string) []map[string]any {
		t.Helper()
		entries := logs.next(t)
		var got []string
		for _, entry := range entries {
			line, _ := json.Marshal(entry)
			if strings.Contains(string(line), secret) || strings.Contains(string(line), "@") {
				t.Errorf("personal data in %s", line)
			}
			if entry["message"] != "email not sent" {
				got = append(got, entry["message"].(string))
			}
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return entries
	}
	charge := func(name, key string) int {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"id": "evt_1", "object": "event", "type": "payment_intent.succeeded", "api_version": stripe.APIVersion,
			"data": map[string]any{"object": map[string]any{
				"id": w.id("pi_" + name), "object": "payment_intent", "amount": 300, "created": time.Now().Unix(),
				"metadata": map[string]string{"userId": w.id(name), "matchId": w.match, "name": secret, "email": name + "@example.com"},
			}},
		})
		signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: payload, Secret: key})
		request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
		request.Header.Set("Stripe-Signature", signed.Header)
		answer := httptest.NewRecorder()
		handleStripeWebhook(answer, request)
		return answer.Code
	}
	call := func(handler http.HandlerFunc, name string, body map[string]interface{}) {
		t.Helper()
		if code, text := w.call(handler, name, body); code != 200 {
			t.Fatalf("%s: %d %s", name, code, text)
		}
	}

	if code := charge("ana", "whsec_other"); code != 400 {
		t.Errorf("wrong signature: %d", code)
	}
	if got := expect("Stripe's signature is not valid"); got[0]["severity"] != "ERROR" {
		t.Errorf("got %v", got)
	}

	charge("ana", "whsec_test")
	if got := expect("card payment booked"); got[0]["player"] != w.id("ana") || got[0]["match"] != w.match ||
		got[0]["payment"] != w.id("pi_ana") || got[0]["cents"] != 300.0 {
		t.Errorf("got %v", got)
	}
	charge("ana", "whsec_test")
	expect("card payment already saved")
	charge("leo", "whsec_test")
	if got := expect("card payment became credit"); got[0]["reason"] != errMatchFull.Error() {
		t.Errorf("got %v", got)
	}

	call(handleRemoveFromMatch, "ana", map[string]interface{}{
		"matchId": w.match, "intentId": w.id("pi_ana"), "acceptLate": true})
	expect("left late, credit pending")
	call(handlePayWithCredit, "leo", map[string]interface{}{"matchId": w.match})
	if got := expect("credit payment booked", "late leaver got credit"); got[0]["cents"] != 300.0 ||
		got[1]["player"] != w.id("ana") || got[1]["cents"] != 300.0 {
		t.Errorf("got %v", got)
	}
	w.credit("ana", 300)

	code, text := w.call(handlePayWithCredit, "noa", map[string]interface{}{"matchId": w.match})
	w.expect(code, text, 409, errMatchFull.Error())
	if got := expect("request refused"); got[0]["reason"] != errMatchFull.Error() || got[0]["player"] != w.id("noa") {
		t.Errorf("got %v", got)
	}

	token, err := shareSpot(w.ctx, w.id("leo"), w.match, false)
	w.must(err)
	call(handleClaimSpot, "noa", map[string]interface{}{"token": token})
	if got := expect("spot passed"); got[0]["from"] != w.id("leo") || got[0]["player"] != w.id("noa") || got[0]["payer"] != w.id("leo") {
		t.Errorf("got %v", got)
	}
}
