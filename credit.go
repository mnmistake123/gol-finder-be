package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	errAlreadyBooked  = errors.New("you already have a spot in this match")
	errNotEnough      = errors.New("not enough app credit")
	errNotOpenToBook  = errors.New("this match is not open for booking")
	errMatchFull      = errors.New("this match is full")
)

// activeBookings selects the bookings that currently hold a spot in a match.
func activeBookings(matchId string) firestore.Query {
	return firestoreClient.Collection("paymentRecords").
		Where("matchId", "==", matchId).
		Where("isCanceled", "==", false)
}

// checkSpot reports whether this player can still take a spot. The app saves
// Players as text; without a valid number there is no limit.
func checkSpot(match map[string]interface{}, bookings []*firestore.DocumentSnapshot, uid string) error {
	for _, booking := range bookings {
		if booking.Data()["userId"] == uid {
			return errAlreadyBooked
		}
	}
	if spots := spotsOf(match); spots > 0 && len(bookings) >= spots {
		return errMatchFull
	}
	return nil
}

// spotsOf is how many players fit in a match, or 0 when there is no limit.
func spotsOf(match map[string]interface{}) int {
	text, _ := match["Players"].(string)
	spots, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || spots < 0 {
		return 0
	}
	return spots
}

func writeJSON(w http.ResponseWriter, value interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

// readBalance returns the player's app credit in cents.
func readBalance(doc *firestore.DocumentSnapshot, err error) (int64, error) {
	if status.Code(err) == codes.NotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	balance, _ := doc.Data()["balance"].(int64)
	return balance, nil
}

// userContact looks up the name and email used for booking emails.
func userContact(ctx context.Context, uid string) (name string, email string) {
	doc, err := firestoreClient.Collection("Users").Doc(uid).Get(ctx)
	if err != nil {
		logFailure("can't read player", err, "player", uid)
		return "", ""
	}
	name, _ = doc.Data()["name"].(string)
	email, _ = doc.Data()["email"].(string)
	return name, email
}

func handleBalance(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	balance, err := readBalance(firestoreClient.Collection("UserBalance").Doc(uid).Get(r.Context()))
	if err != nil {
		logFailure("can't read credit", err, "player", uid)
		http.Error(w, "Failed to read balance", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]int64{"balance": balance})
}

// handlePayWithCredit books a match that the player's credit covers in full.
func handlePayWithCredit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	if !requireAdult(w, r.Context(), uid) {
		return
	}
	var body struct {
		MatchId string `json:"matchId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MatchId == "" || strings.Contains(body.MatchId, "/") {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	name, email := userContact(ctx, uid)
	records := firestoreClient.Collection("paymentRecords")
	recordRef := records.Doc("credit_" + records.NewDoc().ID)
	matchRef := firestoreClient.Collection("Grounds").Doc(body.MatchId)
	balanceRef := firestoreClient.Collection("UserBalance").Doc(uid)
	var match map[string]interface{}
	var due []*firestore.DocumentSnapshot
	var paid int64

	err := firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		matchDoc, err := tx.Get(matchRef)
		if status.Code(err) == codes.NotFound {
			return errNotOpenToBook
		}
		if err != nil {
			return err
		}
		match = matchDoc.Data()
		start, ok := match["GameTimestamp"].(time.Time)
		if !ok || time.Now().After(start) || isCanceledMatch(match) {
			return errNotOpenToBook
		}
		amount, err := feeToCents(match["Fee"])
		if err != nil {
			return errNotOpenToBook
		}

		bookings, err := tx.Documents(activeBookings(body.MatchId)).GetAll()
		if err != nil {
			return err
		}
		if err := checkSpot(match, bookings, uid); err != nil {
			return err
		}

		pending, err := tx.Documents(pendingCredit(body.MatchId)).GetAll()
		if err != nil {
			return err
		}
		if ownRecord(pending, uid) != nil {
			return errAlreadyPaid
		}
		due = repaid(match, len(bookings)+1, pending)

		balance, err := readBalance(tx.Get(balanceRef))
		if err != nil {
			return err
		}
		if balance < amount {
			return errNotEnough
		}
		paid = amount

		if err := tx.Create(recordRef, map[string]interface{}{
			"userId":          uid,
			"matchId":         body.MatchId,
			"email":           email,
			"displayName":     name,
			"amount":          amount,
			"timestamp":       time.Now(),
			"paymentIntentID": recordRef.ID,
			"paymentMethod":   "credit",
			"isComfirmed":     true,
			"isCanceled":      false,
		}); err != nil {
			return err
		}
		if err := tx.Set(balanceRef, map[string]interface{}{
			"userId":  uid,
			"balance": balance - amount,
		}, firestore.MergeAll); err != nil {
			return err
		}
		return repay(tx, due)
	})
	if errors.Is(err, errAlreadyBooked) || errors.Is(err, errMatchFull) || errors.Is(err, errNotEnough) || errors.Is(err, errNotOpenToBook) || errors.Is(err, errAlreadyPaid) {
		refuse(w, err, "match", body.MatchId, "player", uid)
		return
	}
	if err != nil {
		logFailure("can't pay with credit", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to pay with credit", http.StatusInternalServerError)
		return
	}

	logEvent("credit payment booked", "match", body.MatchId, "player", uid, "payment", recordRef.ID, "cents", paid)
	noticeRepaid(ctx, match, due)
	when, where := matchDetails(match)
	sendEmail(confirmedEmail(), email, name, body.MatchId, when, where)
	writeJSON(w, map[string]bool{"success": true})
}
