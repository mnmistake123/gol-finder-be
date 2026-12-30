package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v75"
	"github.com/stripe/stripe-go/v75/customer"
	"github.com/stripe/stripe-go/v75/ephemeralkey"
	"github.com/stripe/stripe-go/v75/paymentintent"
	"github.com/stripe/stripe-go/v75/webhook"

	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var firestoreClient *firestore.Client

var authClient *auth.Client

var errAlreadyCanceled = errors.New("booking already cancelled")

func main() {
	ctx := context.Background()

	var err error
	firestoreClient, err = initFirestore(ctx)
	if err != nil {
		logFailure("can't connect to Firestore", err)
		os.Exit(1)
	}
	defer firestoreClient.Close()

	stripe.Key = os.Getenv("STRIPE_SECRET_KEY")

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "Server is running")
	})

	http.HandleFunc("/payment-sheet", handlePaymentSheet)
	http.HandleFunc("/comfirmation-web-hook", handleStripeWebhook)
	http.HandleFunc("/remove-from-match", handleRemoveFromMatch)
	http.HandleFunc("/pay-with-credit", handlePayWithCredit)
	http.HandleFunc("/rejoin-match", handleRejoinMatch)
	http.HandleFunc("/share-spot", handleShareSpot)
	http.HandleFunc("/claim-spot", handleClaimSpot)
	http.HandleFunc("/balance", handleBalance)
	http.HandleFunc("/delete-account", handleDeleteAccount)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	logEvent("server running", "port", port)
	server := http.Server{
		Addr:     ":" + port,
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	logFailure("server stopped", server.ListenAndServe())
	os.Exit(1)
}

// requireUser returns the Firebase user ID from the request's ID token. It
// answers 401 and returns false when the token is missing or invalid.
func requireUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	idToken, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || idToken == "" {
		http.Error(w, "Sign in required", http.StatusUnauthorized)
		return "", false
	}
	token, err := authClient.VerifyIDToken(r.Context(), idToken)
	if err != nil {
		logger.Warn("invalid sign-in", "error", errorText(err))
		http.Error(w, "Sign in required", http.StatusUnauthorized)
		return "", false
	}
	return token.UID, true
}

func handlePaymentSheet(w http.ResponseWriter, r *http.Request) {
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
		Email     string  `json:"email"`
		MatchId    string `json:"matchId"`
		Name      string  `json:"name"`
		MatchDate string  `json:"matchDate"`
		Location  string  `json:"location"`
	}

	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// The price comes from the match in Firestore, never from the app.
	if body.MatchId == "" || strings.Contains(body.MatchId, "/") {
		http.Error(w, "Invalid match id", http.StatusBadRequest)
		return
	}
	matchDoc, err := firestoreClient.Collection("Grounds").Doc(body.MatchId).Get(r.Context())
	if status.Code(err) == codes.NotFound {
		http.Error(w, "Match not found", http.StatusNotFound)
		return
	}
	if err != nil {
		logFailure("can't read match", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if isCanceledMatch(matchDoc.Data()) {
		refuse(w, errors.New("Match is cancelled"), "match", body.MatchId, "player", uid)
		return
	}
	if start, ok := matchDoc.Data()["GameTimestamp"].(time.Time); !ok || time.Now().After(start) {
		refuse(w, errStarted, "match", body.MatchId, "player", uid)
		return
	}
	bookings, err := activeBookings(body.MatchId).Documents(r.Context()).GetAll()
	if err != nil {
		logFailure("can't read bookings", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if err := checkSpot(matchDoc.Data(), bookings, uid); err != nil {
		refuse(w, err, "match", body.MatchId, "player", uid)
		return
	}
	pending, err := pendingCredit(body.MatchId).Documents(r.Context()).GetAll()
	if err != nil {
		logFailure("can't read late leavers", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if ownRecord(pending, uid) != nil {
		refuse(w, errAlreadyPaid, "match", body.MatchId, "player", uid)
		return
	}
	amount, err := feeToCents(matchDoc.Data()["Fee"])
	if err != nil {
		logFailure("match has no valid fee", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Match has no valid fee", http.StatusUnprocessableEntity)
		return
	}

	cparams := &stripe.CustomerParams{
		Email: stripe.String(body.Email),
		Name:  stripe.String(body.Name),
	}

	c, err := customer.New(cparams)
	if err != nil {
		logFailure("Stripe didn't create the customer", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to create customer", http.StatusInternalServerError)
		return
	}

	ekparams := &stripe.EphemeralKeyParams{
		Customer:      stripe.String(c.ID),
		StripeVersion: stripe.String("2023-08-16"),
	}

	ek, err := ephemeralkey.New(ekparams)
	if err != nil {
		logFailure("Stripe didn't create the key for the app", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to create ephemeral key", http.StatusInternalServerError)
		return
	}

	// The email shows the match as saved, not as the app describes it.
	when, where := matchDetails(matchDoc.Data())
	piparams := &stripe.PaymentIntentParams{
		Amount:   stripe.Int64(amount),
		Currency: stripe.String(string(stripe.CurrencyUSD)),
		Customer: stripe.String(c.ID),
		AutomaticPaymentMethods: &stripe.PaymentIntentAutomaticPaymentMethodsParams{
			Enabled: stripe.Bool(true),
		},
		Metadata: map[string]string{
			"email": body.Email,
			"userId": uid,
			"matchId": body.MatchId,
			"name": body.Name,
			"matchDate": when,
			"location": where,
		},
	}
	
	pi, err := paymentintent.New(piparams)
	if err != nil {
		logFailure("Stripe didn't create the payment", err, "match", body.MatchId, "player", uid)
		http.Error(w, "Failed to create payment intent", http.StatusInternalServerError)
		return
	}
	logEvent("card payment started", "match", body.MatchId, "player", uid, "payment", pi.ID, "cents", amount)

	resp := struct {
		PaymentIntent  string `json:"paymentIntent"`
		EphemeralKey   string `json:"ephemeralKey"`
		Customer       string `json:"customer"`
		PublishableKey string `json:"publishableKey"`
	}{
		PaymentIntent:  pi.ClientSecret,
		EphemeralKey:   ek.Secret,
		Customer:       c.ID,
		PublishableKey: os.Getenv("STRIPE_PUBLISHABLE_KEY"),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// feeToCents converts the Fee string saved by the app (USD, such as "3",
// "2.50" or "1,000.00") into cents.
func feeToCents(fee interface{}) (int64, error) {
	text, ok := fee.(string)
	if !ok {
		return 0, fmt.Errorf("fee is %T, expected string", fee)
	}
	value, err := strconv.ParseFloat(strings.ReplaceAll(text, ",", ""), 64)
	if err != nil {
		return 0, err
	}
	cents := math.Round(value * 100)
	if !(cents > 0 && cents <= 99999999) {
		return 0, fmt.Errorf("fee %q out of range", text)
	}
	return int64(cents), nil
}

func handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	const MaxBodyBytes = int64(65536)
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	payload, err := ioutil.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Read error", http.StatusServiceUnavailable)
		return
	}

	event, err := webhook.ConstructEvent(payload, r.Header.Get("Stripe-Signature"), os.Getenv("STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		if r.Header.Get("Stripe-Signature") == "" {
			logger.Warn("call without Stripe's signature")
		} else {
			// Most likely a wrong STRIPE_WEBHOOK_SECRET: paid spots are not saved.
			logFailure("Stripe's signature is not valid", err)
		}
		http.Error(w, "Signature error", http.StatusBadRequest)
		return
	}

	if event.Type == "payment_intent.succeeded" {
		var paymentIntent stripe.PaymentIntent
		if err := json.Unmarshal(event.Data.Raw, &paymentIntent); err != nil {
			logFailure("can't read Stripe's payment", err, "event", event.ID)
			http.Error(w, "Error parsing payment intent", http.StatusBadRequest)
			return
		}

		customerEmail := paymentIntent.Metadata["email"]
		userId := paymentIntent.Metadata["userId"]
		matchId := paymentIntent.Metadata["matchId"]
		customerName := paymentIntent.Metadata["name"]
		matchDate := paymentIntent.Metadata["matchDate"]
		matchLocation := paymentIntent.Metadata["location"]

		timestamp := time.Unix(paymentIntent.Created, 0)

		ctx := context.Background()
	
		confirmed, err := saveOrderToFirestore(ctx, userId, matchId, customerEmail, customerName, paymentIntent.Amount, timestamp, paymentIntent.ID)
		if err != nil {
			logFailure("card payment not saved, Stripe will try again", err, "match", matchId, "player", userId, "payment", paymentIntent.ID, "cents", paymentIntent.Amount)
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}

		// The booking is saved, so an email failure is only logged.
		if confirmed {
			sendEmail(confirmedEmail(), customerEmail, customerName, matchId, matchDate, matchLocation)
		}
	}

	w.WriteHeader(http.StatusOK)
}

func handleRemoveFromMatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	uid, ok := requireUser(w, r)
	if !ok {
		return
	}

	var body struct {
		MatchId   string `json:"matchId"`
		IntentId  string `json:"intentId"`
		// The player saw that leaving late may not give the payment back.
		// Older versions of the app don't send it, so they are refused.
		AcceptLate bool `json:"acceptLate"`
	}

	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	ctx := context.Background()

	if body.IntentId == "" || strings.Contains(body.IntentId, "/") {
		http.Error(w, "Invalid payment id", http.StatusBadRequest)
		return
	}

	paymentRecordRef := firestoreClient.Collection("paymentRecords").Doc(body.IntentId)
	paymentRecordDoc, err := paymentRecordRef.Get(ctx)
	if err != nil {
		if status.Code(err) != codes.NotFound {
			logFailure("can't read booking", err, "match", body.MatchId, "player", uid, "payment", body.IntentId)
		}
		http.Error(w, "Payment record not found", http.StatusNotFound)
		return
	}

	paymentData := paymentRecordDoc.Data()
	if paymentData["userId"] != uid || paymentData["matchId"] != body.MatchId || paymentData["paymentIntentID"] != body.IntentId {
		http.Error(w, "Payment record does not match provided credentials", http.StatusBadRequest)
		return
	}

	amount, hasAmount := paymentData["amount"].(int64)
	if confirmed, _ := paymentData["isComfirmed"].(bool); !confirmed || !hasAmount {
		http.Error(w, "Payment was not successful", http.StatusBadRequest)
		return
	}

	groundDoc, err := firestoreClient.Collection("Grounds").Doc(body.MatchId).Get(ctx)
	if err != nil {
		logFailure("can't read the match of a booking", err, "match", body.MatchId, "player", uid, "payment", body.IntentId)
		http.Error(w, "Match not found", http.StatusNotFound)
		return
	}

	matchData := groundDoc.Data()
	gameTimestamp, ok := matchData["GameTimestamp"].(time.Time)
	if !ok {
		logFailure("match has no valid date", nil, "match", body.MatchId, "player", uid)
		http.Error(w, "Invalid match data timestamp", http.StatusInternalServerError)
		return
	}

	// Somebody else paid this spot and passed it on, so the credit is theirs.
	passed := moneyOwner(paymentData) != uid
	now := time.Now()
	if now.After(gameTimestamp.Add(-lateWindow)) && !freeToLeave(matchData, paymentData, now) {
		if !body.AcceptLate {
			writeJSON(w, map[string]interface{}{
				"success": false,
				"error":   "Cancellation must be done at least 24 hours before the game",
			})
			return
		}
		err := leaveLate(ctx, paymentRecordRef, uid, body.MatchId)
		if errors.Is(err, errAlreadyCanceled) {
			writeJSON(w, map[string]interface{}{"success": false, "error": "This booking was already cancelled"})
			return
		}
		if spotError(w, err, "match", body.MatchId, "player", uid, "payment", body.IntentId) {
			return
		}
		logEvent("left late, credit pending", "match", body.MatchId, "player", uid, "payment", body.IntentId, "payer", moneyOwner(paymentData), "cents", amount)
		sendNotice(leftLateEmail(passed), paymentData, matchData)
		writeJSON(w, map[string]interface{}{"success": true, "credit": "pending"})
		return
	}

	customerEmail, _ := paymentData["email"].(string)
	customerName, _ := paymentData["displayName"].(string)
	if customerEmail == "" {
		customerName, customerEmail = userContact(ctx, uid)
	}
	matchDate, matchLocation := matchDetails(matchData)

	err = firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		// Re-read inside the transaction so a booking can only be credited once,
		// even if two cancel requests arrive at the same time.
		recordDoc, err := tx.Get(paymentRecordRef)
		if err != nil {
			return err
		}
		// The spot may have been passed on a moment ago.
		if canceled, _ := recordDoc.Data()["isCanceled"].(bool); canceled || recordDoc.Data()["userId"] != uid {
			return errAlreadyCanceled
		}

		if err := tx.Update(paymentRecordRef, []firestore.Update{
			{Path: "isCanceled", Value: true},
			{Path: "passToken", Value: firestore.Delete},
		}); err != nil {
			return err
		}
		return addCredit(tx, moneyOwner(recordDoc.Data()), amount)
	})
	if errors.Is(err, errAlreadyCanceled) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "This booking was already cancelled",
		})
		return
	}
	if err != nil {
		logFailure("can't save that a player left", err, "match", body.MatchId, "player", uid, "payment", body.IntentId)
		http.Error(w, "Failed to process cancellation", http.StatusInternalServerError)
		return
	}

	logEvent("left with credit", "match", body.MatchId, "player", uid, "payment", body.IntentId, "payer", moneyOwner(paymentData), "cents", amount)

	// Sent after the commit: transactions can be retried, and an email failure
	// must not undo a cancellation.
	sendEmail(leftEmail(passed), customerEmail, customerName, body.MatchId, matchDate, matchLocation)
	if passed {
		name, email := userContact(ctx, moneyOwner(paymentData))
		sendEmail(guestLeftEmail(), email, name, body.MatchId, matchDate, matchLocation)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"success": "true",
		"message": "Successfully removed from match",
		"balance": fmt.Sprintf("%d", amount),
	})
}

func initFirestore(ctx context.Context) (*firestore.Client, error) {
    // Credentials come from the environment: the service account on Cloud Run,
    // or `gcloud auth application-default login` on a developer's machine.
    conf := &firebase.Config{
        ProjectID: os.Getenv("FIREBASE_PROJECT_ID"),
    }

    app, err := firebase.NewApp(ctx, conf)
    if err != nil {
        return nil, err
    }
    authClient, err = app.Auth(ctx)
    if err != nil {
        return nil, err
    }
    return app.Firestore(ctx)
}

func isCanceledMatch(match map[string]interface{}) bool {
	state, ok := match["status"].(string)
	if !ok {
		state, _ = match["Status"].(string)
	}
	return state == "Canceled"
}

// saveOrderToFirestore records a paid booking once; Stripe can send the same
// event again. If the match was cancelled, deleted or filled in the meantime, the
// money goes to the player's app credit. It reports whether a new spot was confirmed.
func saveOrderToFirestore(ctx context.Context, userId string, matchId string, email string, name string, amount int64, timestamp time.Time, paymentIntentID string) (bool, error) {
	recordRef := firestoreClient.Collection("paymentRecords").Doc(paymentIntentID)
	matchRef := firestoreClient.Collection("Grounds").Doc(matchId)
	balanceRef := firestoreClient.Collection("UserBalance").Doc(userId)
	confirmed := false
	repeated := false
	var refused error // why this payment got no spot
	var match map[string]interface{}
	var due []*firestore.DocumentSnapshot

	err := firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		confirmed = false
		repeated = false
		refused = nil
		due = nil

		_, err := tx.Get(recordRef)
		if err == nil {
			repeated = true
			return nil // already recorded
		}
		if status.Code(err) != codes.NotFound {
			return err
		}

		matchDoc, err := tx.Get(matchRef)
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		match = matchDoc.Data()
		if status.Code(err) == codes.NotFound || isCanceledMatch(match) {
			refused = errNotOpenToBook
		} else {
			bookings, err := tx.Documents(activeBookings(matchId)).GetAll()
			if err != nil {
				return err
			}
			// Two players can pay for the last spot at once.
			refused = checkSpot(match, bookings, userId)
			if refused == nil {
				pending, err := tx.Documents(pendingCredit(matchId)).GetAll()
				if err != nil {
					return err
				}
				due = repaid(match, len(bookings)+1, pending)
			}
		}

		if err := tx.Create(recordRef, map[string]interface{}{
			"userId":          userId,
			"matchId":         matchId,
			"email":           email,
			"displayName":     name,
			"amount":          amount,
			"timestamp":       timestamp,
			"paymentIntentID": paymentIntentID,
			"isComfirmed":     true,
			"isCanceled":      refused != nil,
		}); err != nil {
			return err
		}

		if refused != nil {
			return tx.Set(balanceRef, map[string]interface{}{
				"userId":  userId,
				"balance": firestore.Increment(amount),
			}, firestore.MergeAll)
		}
		confirmed = true
		return repay(tx, due)
	})
	if err == nil {
		details := []any{"match", matchId, "player", userId, "payment", paymentIntentID, "cents", amount}
		switch {
		case repeated:
			logEvent("card payment already saved", details...)
		case refused != nil:
			logEvent("card payment became credit", append(details, "reason", refused.Error())...)
		default:
			logEvent("card payment booked", details...)
		}
		noticeRepaid(ctx, match, due)
		if refused != nil {
			when, where := matchDetails(match)
			sendEmail(noSpotEmail(refused), email, name, matchId, when, where)
		}
	}
	return confirmed, err
}
