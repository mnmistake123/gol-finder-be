package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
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
	resend "github.com/resend/resend-go/v3"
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
		log.Fatalf("Failed to initialize Firestore: %v", err)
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
	fmt.Println("Server running on port", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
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
		log.Printf("Invalid ID token: %v", err)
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
		log.Printf("Error reading match %s: %v", body.MatchId, err)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if isCanceledMatch(matchDoc.Data()) {
		http.Error(w, "Match is cancelled", http.StatusConflict)
		return
	}
	if start, ok := matchDoc.Data()["GameTimestamp"].(time.Time); !ok || time.Now().After(start) {
		http.Error(w, "This match already started", http.StatusConflict)
		return
	}
	bookings, err := activeBookings(body.MatchId).Documents(r.Context()).GetAll()
	if err != nil {
		log.Printf("Error reading bookings of %s: %v", body.MatchId, err)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if err := checkSpot(matchDoc.Data(), bookings, uid); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	pending, err := pendingCredit(body.MatchId).Documents(r.Context()).GetAll()
	if err != nil {
		log.Printf("Error reading late leavers of %s: %v", body.MatchId, err)
		http.Error(w, "Failed to read match", http.StatusInternalServerError)
		return
	}
	if ownRecord(pending, uid) != nil {
		http.Error(w, errAlreadyPaid.Error(), http.StatusConflict)
		return
	}
	amount, err := feeToCents(matchDoc.Data()["Fee"])
	if err != nil {
		log.Printf("Bad fee on match %s: %v", body.MatchId, err)
		http.Error(w, "Match has no valid fee", http.StatusUnprocessableEntity)
		return
	}

	cparams := &stripe.CustomerParams{
		Email: stripe.String(body.Email),
		Name:  stripe.String(body.Name),
	}

	c, err := customer.New(cparams)
	if err != nil {
		http.Error(w, "Failed to create customer", http.StatusInternalServerError)
		return
	}

	ekparams := &stripe.EphemeralKeyParams{
		Customer:      stripe.String(c.ID),
		StripeVersion: stripe.String("2023-08-16"),
	}

	ek, err := ephemeralkey.New(ekparams)
	if err != nil {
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
		http.Error(w, "Failed to create payment intent", http.StatusInternalServerError)
		return
	}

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
		log.Printf("Webhook error: %v", err)
		http.Error(w, "Signature error", http.StatusBadRequest)
		return
	}

	if event.Type == "payment_intent.succeeded" {
		var paymentIntent stripe.PaymentIntent
		if err := json.Unmarshal(event.Data.Raw, &paymentIntent); err != nil {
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
			fmt.Println("Error saving order to Firestore:", err)
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}

		// The booking is saved, so an email failure is only logged.
		if confirmed {
			if err := sendConfirmationEmail(customerName, customerEmail, matchDate, matchLocation); err != nil {
				fmt.Println("Error sending email:", err)
			}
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
		log.Printf("Match not found %v", err)
		http.Error(w, "Match not found", http.StatusNotFound)
		return
	}

	matchData := groundDoc.Data()
	gameTimestamp, ok := matchData["GameTimestamp"].(time.Time)
	if !ok {
		log.Printf("Invalid match data timestamp %v", gameTimestamp)
		http.Error(w, "Invalid match data timestamp", http.StatusInternalServerError)
		return
	}

	now := time.Now()
	if now.After(gameTimestamp.Add(-lateWindow)) {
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
		if spotError(w, err) {
			return
		}
		sendNotice(paymentData, matchData, "Saliste del partido",
			"Tu cupo quedó libre. Si el partido se llena o se cancela, tu pago vuelve como saldo en la app. Si se juega sin llenarse, no se devuelve.")
		writeJSON(w, map[string]interface{}{"success": true, "credit": "pending"})
		return
	}

	customerEmail, _ := paymentData["email"].(string)
	customerName, _ := paymentData["displayName"].(string)
	if customerEmail == "" {
		customerName, customerEmail = userContact(ctx, uid)
	}
	matchDate, _ := matchData["Date"].(string)
	matchLocation, _ := matchData["Address"].(string)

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
		fmt.Println("Error in transaction:", err)
		http.Error(w, "Failed to process cancellation", http.StatusInternalServerError)
		return
	}

	// Sent after the commit: transactions can be retried, and an email failure
	// must not undo a cancellation.
	if customerEmail != "" {
		if err := sendCancellationEmail(customerName, customerEmail, matchDate, matchLocation); err != nil {
			fmt.Println("Can't send Cancellation Email", err)
		}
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
	var match map[string]interface{}
	var due []*firestore.DocumentSnapshot

	err := firestoreClient.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		confirmed = false
		due = nil

		_, err := tx.Get(recordRef)
		if err == nil {
			return nil // already recorded
		}
		if status.Code(err) != codes.NotFound {
			return err
		}

		matchDoc, err := tx.Get(matchRef)
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		canceled := status.Code(err) == codes.NotFound || isCanceledMatch(matchDoc.Data())
		if !canceled {
			bookings, err := tx.Documents(activeBookings(matchId)).GetAll()
			if err != nil {
				return err
			}
			// Two players can pay for the last spot at once.
			match = matchDoc.Data()
			canceled = checkSpot(match, bookings, userId) != nil
			if !canceled {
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
			"isCanceled":      canceled,
		}); err != nil {
			return err
		}

		if canceled {
			return tx.Set(balanceRef, map[string]interface{}{
				"userId":  userId,
				"balance": firestore.Increment(amount),
			}, firestore.MergeAll)
		}
		confirmed = true
		return repay(tx, due)
	})
	if err == nil {
		noticeRepaid(ctx, match, due)
	}
	return confirmed, err
}

// emailSender is the "From" of every email. Set RESEND_FROM once a domain is
// verified in Resend; the resend.dev address only works for testing.
func emailSender() string {
    if from := os.Getenv("RESEND_FROM"); from != "" {
        return from
    }
    return "GolFinder <onboarding@resend.dev>"
}

func sendConfirmationEmail(name string, to string, date string, location string) error {
	apiKey := os.Getenv("RESEND_API_KEY")
	client := resend.NewClient(apiKey)

	params := &resend.SendEmailRequest{
		From:    emailSender(),
		To:      []string{to},
		Subject: "🎉 Tu partido ha sido confirmado",
		Html: fmt.Sprintf(`
			<h2>¡Hola %s!</h2>
			<h2>¡Gracias por tu pago!</h2>
			<p>Tu partido en <strong>GolFinder</strong> ha sido confirmado.</p>
			<p><b>Fecha:</b> %s<br/>
			<b>Lugar:</b> %s</p>
			<p>¡Nos vemos en la cancha! ⚽</p>
		`, name, date, location),
	}

	email, err := client.Emails.Send(params)
	if err != nil {
		return err
	}

	fmt.Println("Email sent! ID:", email.Id)
	return nil
}

func sendCancellationEmail(name string, to string, date string, location string) error {
	apiKey := os.Getenv("RESEND_API_KEY")
	client := resend.NewClient(apiKey)

	params := &resend.SendEmailRequest{
		From:    emailSender(),
		To:      []string{to},
		Subject: "❌ Tu cancelación ha sido procesada",
		Html: fmt.Sprintf(`
			<h2>¡Hola %s!</h2>
			<h2>Tu cancelación ha sido procesada</h2>
			<p>Hemos cancelado tu participación en el partido de <strong>GolFinder</strong>.</p>
			<p><b>Fecha:</b> %s<br/>
			<b>Lugar:</b> %s</p>
			<p>Te hemos reembolsado el monto correspondiente a tu saldo.</p>
			<p>¡Esperamos verte en un próximo partido! ⚽</p>
		`, name, date, location),
	}

	email, err := client.Emails.Send(params)
	if err != nil {
		return err
	}

	fmt.Println("Cancellation email sent! ID:", email.Id)
	return nil
}
