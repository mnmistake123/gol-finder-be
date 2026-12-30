package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
)

// These use the Firestore and Auth emulators, never the real database:
//   firebase emulators:exec --only firestore,auth --project demo-yaf "go test ./..."
// Players have no email here, so nothing is ever sent.

type world struct {
	t     *testing.T
	ctx   context.Context
	match string
	seq   int
}

func newWorld(t *testing.T, players string, startsIn time.Duration) *world {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" || os.Getenv("FIREBASE_AUTH_EMULATOR_HOST") == "" {
		t.Skip("needs the Firestore and Auth emulators")
	}
	t.Setenv("FIREBASE_PROJECT_ID", "demo-yaf")
	t.Setenv("RESEND_API_KEY", "")
	ctx := context.Background()
	if firestoreClient == nil {
		var err error
		if firestoreClient, err = initFirestore(ctx); err != nil {
			t.Fatal(err)
		}
	}
	w := &world{t: t, ctx: ctx, match: fmt.Sprintf("m%d", time.Now().UnixNano())}
	w.set("Grounds/"+w.match, map[string]interface{}{
		"status": "Active", "Players": players, "Fee": "3", "GameTimestamp": time.Now().Add(startsIn),
	})
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) set(path string, data map[string]interface{}) {
	w.t.Helper()
	_, err := firestoreClient.Doc(path).Set(w.ctx, data)
	w.must(err)
}

// id keeps the players of each test apart.
func (w *world) id(name string) string { return w.match + "_" + name }

func (w *world) pay(names ...string) {
	w.t.Helper()
	for _, name := range names {
		confirmed, err := saveOrderToFirestore(w.ctx, w.id(name), w.match, "", name, 300, time.Now(), w.id("pi_"+name))
		w.must(err)
		if !confirmed {
			w.t.Fatalf("%s got no spot", name)
		}
	}
}

func (w *world) payMany(count int) {
	w.t.Helper()
	for i := 0; i < count; i++ {
		w.seq++
		w.pay(fmt.Sprintf("extra%d", w.seq))
	}
}

func (w *world) leave(name string) {
	w.t.Helper()
	w.must(leaveLate(w.ctx, firestoreClient.Collection("paymentRecords").Doc(w.id("pi_"+name)), w.id(name), w.match))
}

func (w *world) credit(name string, want int64) {
	w.t.Helper()
	got, err := readBalance(firestoreClient.Collection("UserBalance").Doc(w.id(name)).Get(w.ctx))
	w.must(err)
	if got != want {
		w.t.Errorf("%s has %d of credit, want %d", name, got, want)
	}
}

func (w *world) playing(want int) {
	w.t.Helper()
	docs, err := activeBookings(w.match).Documents(w.ctx).GetAll()
	w.must(err)
	if len(docs) != want {
		w.t.Errorf("%d players, want %d", len(docs), want)
	}
}

// call sends a request as a signed-in adult player.
func (w *world) call(handler http.HandlerFunc, name string, body map[string]interface{}) (int, string) {
	w.t.Helper()
	uid := w.id(name)
	if _, err := authClient.GetUser(w.ctx, uid); auth.IsUserNotFound(err) {
		_, err := authClient.CreateUser(w.ctx, (&auth.UserToCreate{}).UID(uid))
		w.must(err)
		w.set("UserPrivate/"+uid, map[string]interface{}{"birthDate": "1990-01-01"})
	}
	custom, err := authClient.CustomToken(w.ctx, uid)
	w.must(err)
	answer, err := http.Post("http://"+os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")+
		"/identitytoolkit.googleapis.com/v1/accounts:signInWithCustomToken?key=fake", "application/json",
		strings.NewReader(fmt.Sprintf(`{"token":%q,"returnSecureToken":true}`, custom)))
	w.must(err)
	defer answer.Body.Close()
	var session struct{ IdToken string }
	w.must(json.NewDecoder(answer.Body).Decode(&session))

	payload, err := json.Marshal(body)
	w.must(err)
	request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer "+session.IdToken)
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	return recorder.Code, strings.TrimSpace(recorder.Body.String())
}

func (w *world) expect(code int, text string, wantCode int, wantText string) {
	w.t.Helper()
	if code != wantCode || !strings.Contains(text, wantText) {
		w.t.Errorf("answer %d %q, want %d %q", code, text, wantCode, wantText)
	}
}

func TestFullMatchIsRepaidByTheNextPlayer(t *testing.T) {
	w := newWorld(t, "3", 5*time.Hour)
	w.pay("ana", "luis", "eva")
	w.leave("ana")
	w.credit("ana", 0)
	w.playing(2)
	w.pay("leo")
	w.credit("ana", 300)
	w.playing(3)
}

func TestNoCreditWhileOtherSpotsAreFree(t *testing.T) {
	w := newWorld(t, "14", 5*time.Hour)
	w.payMany(6)
	w.pay("ana")
	w.leave("ana") // 8 free spots
	w.payMany(7)
	w.credit("ana", 0)
	w.payMany(1)
	w.credit("ana", 300)
}

func TestFirstToLeaveIsRepaidFirst(t *testing.T) {
	w := newWorld(t, "4", 5*time.Hour)
	w.pay("ana", "luis", "eva", "sol")
	w.leave("luis")
	w.leave("ana")
	w.pay("leo")
	w.credit("luis", 300)
	w.credit("ana", 0)
	w.pay("noa")
	w.credit("luis", 300)
	w.credit("ana", 300)
}

func TestTwoPaymentsAtOnceRepayOnce(t *testing.T) {
	w := newWorld(t, "3", 5*time.Hour)
	w.pay("ana", "luis", "eva")
	w.leave("ana")
	var group sync.WaitGroup
	for _, name := range []string{"leo", "noa"} {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := saveOrderToFirestore(w.ctx, w.id(name), w.match, "", name, 300, time.Now(), w.id("pi_"+name)); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	w.playing(3)
	w.credit("ana", 300)
	leo, _ := readBalance(firestoreClient.Collection("UserBalance").Doc(w.id("leo")).Get(w.ctx))
	noa, _ := readBalance(firestoreClient.Collection("UserBalance").Doc(w.id("noa")).Get(w.ctx))
	if leo+noa != 300 {
		t.Errorf("the one left out should have 300, got %d and %d", leo, noa)
	}
}

func TestLeaving(t *testing.T) {
	late := newWorld(t, "3", 5*time.Hour)
	late.pay("ana", "luis")
	body := map[string]interface{}{"matchId": late.match, "intentId": late.id("pi_ana")}

	// The app of today doesn't know the late rule, so it is refused.
	code, text := late.call(handleRemoveFromMatch, "ana", body)
	late.expect(code, text, 200, "at least 24 hours")
	late.playing(2)

	body["acceptLate"] = true
	code, text = late.call(handleRemoveFromMatch, "ana", body)
	late.expect(code, text, 200, `"credit":"pending"`)
	late.playing(1)
	late.credit("ana", 0)
	code, text = late.call(handleRemoveFromMatch, "ana", body)
	late.expect(code, text, 200, "already cancelled")

	early := newWorld(t, "3", 48*time.Hour)
	early.pay("ana")
	code, text = early.call(handleRemoveFromMatch, "ana", map[string]interface{}{"matchId": early.match, "intentId": early.id("pi_ana")})
	early.expect(code, text, 200, "Successfully")
	early.credit("ana", 300)

	started := newWorld(t, "3", -time.Minute)
	started.set("Grounds/"+started.match, map[string]interface{}{"status": "Active", "Players": "3", "Fee": "3", "GameTimestamp": time.Now().Add(time.Hour)})
	started.pay("ana")
	started.set("Grounds/"+started.match, map[string]interface{}{"status": "Active", "Players": "3", "Fee": "3", "GameTimestamp": time.Now().Add(-time.Minute)})
	code, text = started.call(handleRemoveFromMatch, "ana", map[string]interface{}{"matchId": started.match, "intentId": started.id("pi_ana"), "acceptLate": true})
	started.expect(code, text, 409, "already started")
	started.playing(1)
}

func TestLeavingAMatchThatTheHostMoved(t *testing.T) {
	w := newWorld(t, "5", 5*time.Hour)
	w.pay("ana", "luis", "eva")
	leave := func(name string, acceptLate bool) (int, string) {
		return w.call(handleRemoveFromMatch, name, map[string]interface{}{
			"matchId": w.match, "intentId": w.id("pi_" + name), "acceptLate": acceptLate})
	}
	moved := func(freeFor time.Duration) {
		w.set("Grounds/"+w.match, map[string]interface{}{
			"status": "Active", "Players": "5", "Fee": "3", "GameTimestamp": time.Now().Add(5 * time.Hour),
			"movedAt": time.Now(), "freeUntil": time.Now().Add(freeFor)})
	}
	moved(2 * time.Hour)
	w.pay("sol") // already knew the new time

	code, text := leave("ana", false)
	w.expect(code, text, 200, "Successfully")
	w.credit("ana", 300)
	// An older app says that it accepts the late rule. It is not used here.
	code, text = leave("luis", true)
	w.expect(code, text, 200, "Successfully")
	w.credit("luis", 300)
	code, text = leave("luis", true)
	w.expect(code, text, 200, "already cancelled")
	w.credit("luis", 300)

	code, text = leave("sol", false)
	w.expect(code, text, 200, "at least 24 hours")
	code, text = leave("sol", true)
	w.expect(code, text, 200, `"credit":"pending"`)
	w.credit("sol", 0)

	moved(-time.Minute) // the time to leave is over
	code, text = leave("eva", false)
	w.expect(code, text, 200, "at least 24 hours")
	w.credit("eva", 0)
	w.playing(1)
}

func TestComingBackAfterLeavingLate(t *testing.T) {
	w := newWorld(t, "3", 5*time.Hour)
	w.pay("ana", "luis", "eva")
	w.leave("ana")
	body := map[string]interface{}{"matchId": w.match}
	w.set("UserBalance/"+w.id("ana"), map[string]interface{}{"userId": w.id("ana"), "balance": 1000})

	code, text := w.call(handlePayWithCredit, "ana", body)
	w.expect(code, text, 409, "already paid")
	code, text = w.call(handleRejoinMatch, "ana", body)
	w.expect(code, text, 200, "true")
	w.playing(3)
	code, text = w.call(handleRejoinMatch, "ana", body)
	w.expect(code, text, 409, "already have a spot")

	w.leave("ana")
	w.pay("leo")
	w.credit("ana", 1300)
	code, text = w.call(handleRejoinMatch, "ana", body)
	w.expect(code, text, 409, "full")
	code, text = w.call(handleRejoinMatch, "sol", body)
	w.expect(code, text, 409, "full")
}

func TestPayingWithCreditRepaysToo(t *testing.T) {
	w := newWorld(t, "2", 5*time.Hour)
	w.pay("ana", "luis")
	w.leave("ana")
	w.set("UserBalance/"+w.id("leo"), map[string]interface{}{"userId": w.id("leo"), "balance": 500})
	code, text := w.call(handlePayWithCredit, "leo", map[string]interface{}{"matchId": w.match})
	w.expect(code, text, 200, "true")
	w.credit("leo", 200)
	w.credit("ana", 300)
}

func TestPassingTheSpot(t *testing.T) {
	w := newWorld(t, "2", 5*time.Hour)
	w.pay("ana", "luis")
	share := func(name string, stop bool) (int, string, string) {
		code, text := w.call(handleShareSpot, name, map[string]interface{}{"matchId": w.match, "stop": stop})
		var answer struct{ Token string }
		_ = json.Unmarshal([]byte(text), &answer)
		return code, text, answer.Token
	}
	claim := func(name, token string) (int, string) {
		return w.call(handleClaimSpot, name, map[string]interface{}{"token": token})
	}

	code, text, _ := share("leo", false)
	w.expect(code, text, 409, "no spot")

	_, _, stopped := share("ana", false)
	_, _, again := share("ana", false)
	if stopped == "" || stopped != again {
		t.Errorf("asking twice gave %q and %q", stopped, again)
	}
	share("ana", true)
	code, text = claim("leo", stopped)
	w.expect(code, text, 409, "no longer available")

	_, _, token := share("ana", false)
	code, text = claim("ana", token)
	w.expect(code, text, 409, "already have a spot")
	code, text = claim("luis", token)
	w.expect(code, text, 409, "already have a spot")
	code, text = claim("leo", token)
	w.expect(code, text, 200, "true")
	code, text = claim("noa", token)
	w.expect(code, text, 409, "no longer available")
	code, text = claim("noa", "")
	w.expect(code, text, 409, "no longer available")
	w.playing(2)

	// Leo leaves late and the spot is sold: the credit goes to Ana, who paid.
	w.must(leaveLate(w.ctx, firestoreClient.Collection("paymentRecords").Doc(w.id("pi_ana")), w.id("leo"), w.match))
	w.pay("sol")
	w.credit("leo", 0)
	w.credit("ana", 300)
}

func TestTwoFriendsOpenTheSameLink(t *testing.T) {
	w := newWorld(t, "3", 5*time.Hour)
	w.pay("ana")
	token, err := shareSpot(w.ctx, w.id("ana"), w.match, false)
	w.must(err)
	results := make(chan error, 2)
	for _, name := range []string{"leo", "noa"} {
		go func() {
			_, _, err := claimSpot(w.ctx, w.id(name), name, "", token)
			results <- err
		}()
	}
	won := 0
	for i := 0; i < 2; i++ {
		if <-results == nil {
			won++
		}
	}
	if won != 1 {
		t.Errorf("%d friends got the spot, want 1", won)
	}
	w.playing(1)
}
