package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/resend/resend-go/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Leaving with less than this left frees the spot, but the payment comes back
// as credit only if the match fills up or is cancelled. Until then the booking
// has isCanceled and creditPending.
const lateWindow = 24 * time.Hour

var (
	errAlreadyPaid = errors.New("you already paid for this match")
	errNoSpot      = errors.New("you have no spot in this match")
	errSpotGone    = errors.New("this spot is no longer available")
	errStarted     = errors.New("This match already started")
)

// moneyOwner is who gets the credit of a booking: whoever paid, even after
// passing the spot to somebody else.
func moneyOwner(record map[string]interface{}) string {
	if payer, _ := record["paidBy"].(string); payer != "" {
		return payer
	}
	uid, _ := record["userId"].(string)
	return uid
}

// pendingCredit selects the bookings of players who left late.
func pendingCredit(matchId string) firestore.Query {
	return firestoreClient.Collection("paymentRecords").
		Where("matchId", "==", matchId).
		Where("creditPending", "==", true)
}

// repaid picks who gets the credit now. The spots of late leavers are the last
// ones to be sold: with fewer free spots than late leavers, somebody paid for
// one of theirs. The first to leave is the first to be credited.
func repaid(match map[string]interface{}, booked int, pending []*firestore.DocumentSnapshot) []*firestore.DocumentSnapshot {
	spots := spotsOf(match)
	if spots == 0 {
		return nil // no limit, so it never fills up
	}
	free := max(spots-booked, 0)
	if len(pending) <= free {
		return nil
	}
	left := func(doc *firestore.DocumentSnapshot) time.Time {
		at, _ := doc.Data()["leftAt"].(time.Time)
		return at
	}
	sort.SliceStable(pending, func(i, j int) bool { return left(pending[i]).Before(left(pending[j])) })
	return pending[:len(pending)-free]
}

// repay gives late leavers their credit, in the transaction that read them.
func repay(tx *firestore.Transaction, records []*firestore.DocumentSnapshot) error {
	for _, record := range records {
		if err := tx.Update(record.Ref, []firestore.Update{
			{Path: "creditPending", Value: false},
			{Path: "creditedAt", Value: time.Now()},
		}); err != nil {
			return err
		}
		amount, _ := record.Data()["amount"].(int64)
		owner := moneyOwner(record.Data())
		if owner == "" || amount <= 0 {
			log.Printf("Booking %s has no user or amount to credit", record.Ref.ID)
			continue
		}
		if err := addCredit(tx, owner, amount); err != nil {
			return err
		}
	}
	return nil
}

func addCredit(tx *firestore.Transaction, uid string, amount int64) error {
	return tx.Set(firestoreClient.Collection("UserBalance").Doc(uid), map[string]interface{}{
		"userId":  uid,
		"balance": firestore.Increment(amount),
	}, firestore.MergeAll)
}

// openMatch reads a match that can still be joined, left or passed on.
func openMatch(tx *firestore.Transaction, matchId string) (map[string]interface{}, error) {
	doc, err := tx.Get(firestoreClient.Collection("Grounds").Doc(matchId))
	if status.Code(err) == codes.NotFound {
		return nil, errNotOpenToBook
	}
	if err != nil {
		return nil, err
	}
	match := doc.Data()
	start, ok := match["GameTimestamp"].(time.Time)
	if !ok || isCanceledMatch(match) {
		return nil, errNotOpenToBook
	}
	if !time.Now().Before(start) {
		return nil, errStarted
	}
	return match, nil
}

// ownRecord finds this player's booking among some of the match.
func ownRecord(records []*firestore.DocumentSnapshot, uid string) *firestore.DocumentSnapshot {
	for _, record := range records {
		if record.Data()["userId"] == uid {
			return record
		}
	}
	return nil
}

// leaveLate frees the spot and keeps the payment waiting.
func leaveLate(ctx context.Context, recordRef *firestore.DocumentRef, uid string, matchId string) error {
	return firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		record, err := tx.Get(recordRef)
		if err != nil {
			return err
		}
		// The spot may have been passed on a moment ago.
		if canceled, _ := record.Data()["isCanceled"].(bool); canceled || record.Data()["userId"] != uid {
			return errAlreadyCanceled
		}
		if _, err := openMatch(tx, matchId); err != nil {
			return err
		}
		return tx.Update(recordRef, []firestore.Update{
			{Path: "isCanceled", Value: true},
			{Path: "creditPending", Value: true},
			{Path: "leftAt", Value: time.Now()},
			{Path: "passToken", Value: firestore.Delete},
		})
	})
}

// spotRequest reads who is asking and the body of a POST request.
func spotRequest(w http.ResponseWriter, r *http.Request, body interface{}) (string, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return "", false
	}
	uid, ok := requireUser(w, r)
	if !ok {
		return "", false
	}
	if err := json.NewDecoder(r.Body).Decode(body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return "", false
	}
	return uid, true
}

func validId(id string) bool {
	return id != "" && !strings.Contains(id, "/")
}

// spotError answers a refusal by a rule with its text, and anything else with
// a plain failure. It reports whether there was an error.
func spotError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	for _, rule := range []error{errAlreadyBooked, errMatchFull, errNotOpenToBook, errNoSpot, errSpotGone, errStarted} {
		if errors.Is(err, rule) {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
	}
	log.Printf("Spot request failed: %v", err)
	http.Error(w, "Failed to change the spot", http.StatusInternalServerError)
	return true
}

// handleRejoinMatch gives the spot back to a player who left late, without
// paying again, while the payment has not become credit.
func handleRejoinMatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MatchId string `json:"matchId"`
	}
	uid, ok := spotRequest(w, r, &body)
	if !ok {
		return
	}
	if !validId(body.MatchId) {
		http.Error(w, "Invalid match id", http.StatusBadRequest)
		return
	}
	if spotError(w, rejoin(r.Context(), uid, body.MatchId)) {
		return
	}
	writeJSON(w, map[string]bool{"success": true})
}

func rejoin(ctx context.Context, uid string, matchId string) error {
	return firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		match, err := openMatch(tx, matchId)
		if err != nil {
			return err
		}
		pending, err := tx.Documents(pendingCredit(matchId)).GetAll()
		if err != nil {
			return err
		}
		bookings, err := tx.Documents(activeBookings(matchId)).GetAll()
		if err != nil {
			return err
		}
		if err := checkSpot(match, bookings, uid); err != nil {
			return err
		}
		record := ownRecord(pending, uid)
		if record == nil {
			return errNoSpot
		}
		return tx.Update(record.Ref, []firestore.Update{
			{Path: "isCanceled", Value: false},
			{Path: "creditPending", Value: firestore.Delete},
			{Path: "leftAt", Value: firestore.Delete},
		})
	})
}

// handleShareSpot makes the link that passes a paid spot to somebody else, or
// stops it. Asking again returns the same link.
func handleShareSpot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MatchId string `json:"matchId"`
		Stop    bool   `json:"stop"`
	}
	uid, ok := spotRequest(w, r, &body)
	if !ok {
		return
	}
	if !validId(body.MatchId) {
		http.Error(w, "Invalid match id", http.StatusBadRequest)
		return
	}
	token, err := shareSpot(r.Context(), uid, body.MatchId, body.Stop)
	if spotError(w, err) {
		return
	}
	writeJSON(w, map[string]string{"token": token})
}

func shareSpot(ctx context.Context, uid string, matchId string, stop bool) (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	token := ""
	err := firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		if _, err := openMatch(tx, matchId); err != nil {
			return err
		}
		bookings, err := tx.Documents(activeBookings(matchId)).GetAll()
		if err != nil {
			return err
		}
		record := ownRecord(bookings, uid)
		if record == nil {
			return errNoSpot
		}
		if stop {
			token = ""
			return tx.Update(record.Ref, []firestore.Update{{Path: "passToken", Value: firestore.Delete}})
		}
		if token, _ = record.Data()["passToken"].(string); token != "" {
			return nil
		}
		token = hex.EncodeToString(random)
		return tx.Update(record.Ref, []firestore.Update{{Path: "passToken", Value: token}})
	})
	return token, err
}

// handleClaimSpot moves a paid spot to the player who opened its link.
func handleClaimSpot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	uid, ok := spotRequest(w, r, &body)
	if !ok {
		return
	}
	if !requireAdult(w, r.Context(), uid) {
		return
	}
	name, email := userContact(r.Context(), uid)
	before, match, err := claimSpot(r.Context(), uid, name, email, body.Token)
	if spotError(w, err) {
		return
	}

	// The spot is saved, so an email failure is only logged.
	when, where := matchDetails(match)
	if email != "" {
		if err := sendConfirmationEmail(html.EscapeString(name), email, when, html.EscapeString(where)); err != nil {
			log.Printf("Error sending email: %v", err)
		}
	}
	sendNotice(before, match, "Tu cupo ya tiene dueño",
		"Otra persona tomó el cupo que pasaste, así que ya no estás en el partido.")
	writeJSON(w, map[string]bool{"success": true})
}

// claimSpot returns the booking as it was before, and its match.
func claimSpot(ctx context.Context, uid string, name string, email string, token string) (map[string]interface{}, map[string]interface{}, error) {
	if token == "" {
		return nil, nil, errSpotGone
	}
	var before, match map[string]interface{}
	err := firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		found, err := tx.Documents(firestoreClient.Collection("paymentRecords").
			Where("passToken", "==", token).
			Where("isCanceled", "==", false)).GetAll()
		if err != nil {
			return err
		}
		if len(found) != 1 {
			return errSpotGone
		}
		record := found[0]
		before = record.Data()
		matchId, _ := before["matchId"].(string)
		if match, err = openMatch(tx, matchId); err != nil {
			return err
		}
		bookings, err := tx.Documents(activeBookings(matchId)).GetAll()
		if err != nil {
			return err
		}
		if ownRecord(bookings, uid) != nil {
			return errAlreadyBooked
		}
		var paidBy interface{} = moneyOwner(before)
		if paidBy == uid {
			paidBy = firestore.Delete // the spot came back to who paid it
		}
		return tx.Update(record.Ref, []firestore.Update{
			{Path: "userId", Value: uid},
			{Path: "displayName", Value: name},
			{Path: "email", Value: email},
			{Path: "paidBy", Value: paidBy},
			{Path: "passToken", Value: firestore.Delete},
		})
	})
	return before, match, err
}

// noticeRepaid tells late leavers that their payment became credit.
func noticeRepaid(ctx context.Context, match map[string]interface{}, records []*firestore.DocumentSnapshot) {
	for _, record := range records {
		data := record.Data()
		if payer, _ := data["paidBy"].(string); payer != "" {
			data["displayName"], data["email"] = userContact(ctx, payer)
		}
		sendNotice(data, match, "Tu pago volvió como saldo",
			"El partido se llenó, así que tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido.")
	}
}

// sendNotice emails the player of a booking about its match. The change is
// already saved, so a failure is only logged.
func sendNotice(record map[string]interface{}, match map[string]interface{}, subject string, message string) {
	to, _ := record["email"].(string)
	if to == "" {
		return
	}
	name, _ := record["displayName"].(string)
	when, where := matchDetails(match)
	_, err := resend.NewClient(os.Getenv("RESEND_API_KEY")).Emails.Send(&resend.SendEmailRequest{
		From:    emailSender(),
		To:      []string{to},
		Subject: subject,
		Html: fmt.Sprintf("<p>Hola %s,</p><p>%s</p><p><b>Fecha:</b> %s<br/><b>Lugar:</b> %s</p>",
			html.EscapeString(name), message, html.EscapeString(when), html.EscapeString(where)),
	})
	if err != nil {
		log.Printf("Error sending email: %v", err)
	}
}
