package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Ecuador has one offset all year (the islands aside), so no time zone data is
// needed in the container.
var ecuador = time.FixedZone("ECT", -5*60*60)

var errUpcomingMatches = errors.New("Leave your upcoming matches first")

// isAdult reports whether someone born on birthDate (YYYY-MM-DD) is 18 or older.
func isAdult(birthDate string, now time.Time) bool {
	born, err := time.ParseInLocation("2006-01-02", birthDate, ecuador)
	if err != nil {
		return false
	}
	return !now.Before(born.AddDate(18, 0, 0))
}

// requireAdult stops bookings from players who have not completed their profile.
// UserPrivate can be created once by its owner and never changed.
func requireAdult(w http.ResponseWriter, ctx context.Context, uid string) bool {
	doc, err := firestoreClient.Collection("UserPrivate").Doc(uid).Get(ctx)
	if err != nil && status.Code(err) != codes.NotFound {
		logFailure("can't read profile", err, "player", uid)
		http.Error(w, "Failed to read profile", http.StatusInternalServerError)
		return false
	}
	if err == nil {
		if birthDate, _ := doc.Data()["birthDate"].(string); isAdult(birthDate, time.Now()) {
			return true
		}
	}
	http.Error(w, "Complete your profile first", http.StatusForbidden)
	return false
}

// matchDetails is the date and place written in booking emails.
func matchDetails(match map[string]interface{}) (when string, where string) {
	text := func(key string) string {
		value, _ := match[key].(string)
		return value
	}
	if start, ok := match["GameTimestamp"].(time.Time); ok {
		when = dateText(start)
	}
	where = strings.Trim(text("GroundName")+", "+text("Address"), ", ")
	return when, where
}

// handleDeleteAccount removes the signed-in player's account and personal data.
// Payment records and credit stay, without name or email, as money records.
func handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	err := deleteAccount(ctx, uid)
	if errors.Is(err, errUpcomingMatches) {
		refuse(w, err, "player", uid)
		return
	}
	if err != nil {
		logFailure("can't delete account", err, "player", uid)
		http.Error(w, "Failed to delete account", http.StatusInternalServerError)
		return
	}
	logEvent("account deleted", "player", uid)
	writeJSON(w, map[string]bool{"success": true})
}

func deleteAccount(ctx context.Context, uid string) error {
	// Hosts are added by hand and own matches, so they are removed by hand too.
	_, err := firestoreClient.Collection("hosts").Doc(uid).Get(ctx)
	if err == nil {
		return errors.New("host account")
	}
	if status.Code(err) != codes.NotFound {
		return err
	}

	records, err := firestoreClient.Collection("paymentRecords").
		Where("userId", "==", uid).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	for _, record := range records {
		if canceled, _ := record.Data()["isCanceled"].(bool); canceled {
			continue
		}
		matchId, _ := record.Data()["matchId"].(string)
		if matchId == "" {
			continue
		}
		match, err := firestoreClient.Collection("Grounds").Doc(matchId).Get(ctx)
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return err
		}
		start, ok := match.Data()["GameTimestamp"].(time.Time)
		if ok && time.Now().Before(start) && !isCanceledMatch(match.Data()) {
			return errUpcomingMatches
		}
	}

	for _, record := range records {
		if _, err := record.Ref.Set(ctx, map[string]interface{}{
			"email":       "",
			"displayName": "Cuenta eliminada",
		}, firestore.MergeAll); err != nil {
			return err
		}
	}
	for _, collection := range []string{"Users", "UserPrivate"} {
		if _, err := firestoreClient.Collection(collection).Doc(uid).Delete(ctx); err != nil {
			return err
		}
	}
	// Last, so that a failure above can be retried while still signed in.
	if err := authClient.DeleteUser(ctx, uid); err != nil && !auth.IsUserNotFound(err) {
		return err
	}
	return nil
}
