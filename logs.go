package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"

	"github.com/stripe/stripe-go/v75"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Every line is JSON with the fields Google Cloud reads (severity, message), so
// that failures show up as errors and can send an alert. Lines say which match,
// player and payment they are about, never a name, an email or a card.
var logger = newLogger(os.Stdout)

func newLogger(out io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.MessageKey:
				a.Key = "message"
			case slog.LevelKey:
				a.Key = "severity"
				if a.Value.Any() == slog.LevelWarn {
					a.Value = slog.StringValue("WARNING")
				}
			}
			return a
		},
	}))
}

// logEvent records something that happened to a spot, a payment or credit.
// Call it after saving: a transaction can run more than once.
func logEvent(message string, details ...any) {
	logger.Info(message, details...)
}

// logFailure records something that went wrong and somebody has to look at.
// A player who closes the app halfway is not a failure.
func logFailure(message string, err error, details ...any) {
	level := slog.LevelError
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		level = slog.LevelWarn
	}
	logger.Log(context.Background(), level, message, append(details, "error", errorText(err))...)
}

// refuse answers a request that a rule doesn't allow, and records why.
func refuse(w http.ResponseWriter, rule error, details ...any) {
	logger.Info("request refused", append(details, "reason", rule.Error())...)
	http.Error(w, rule.Error(), http.StatusConflict)
}

var emailInText = regexp.MustCompile(`[^\s"'<>(),:;]+@[^\s"'<>(),:;]+`)

// errorText is what an error says, without email addresses. Stripe's errors can
// carry the whole payment, so only what helps to find them there is kept.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var refused *stripe.Error
	if errors.As(err, &refused) {
		text = fmt.Sprintf("Stripe %d %s %s: %s (request %s)",
			refused.HTTPStatusCode, refused.Type, refused.Code, refused.Msg, refused.RequestID)
	}
	return emailInText.ReplaceAllString(text, "[email]")
}
