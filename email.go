package main

import (
	"errors"
	"fmt"
	"html/template"
	"net/mail"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/resend/resend-go/v3"
)

// The design and the voice are the same as in functions/emails.js of the app's
// repository, which sends the emails of cancelled matches: change both. Mail
// apps need tables and inline styles, and the email must read well without the
// logo picture. A dashed red box means a free spot and nothing else.

type email struct {
	Subject string
	Title   string
	Lines   []string
	Match   string // title of the box with the match, so nobody takes it for their next one
	Spot    string // "mine" shows the player's sticker, "free" an empty space
	Button  bool   // link to the match in the app
	Note    string
}

func confirmedEmail() email {
	return email{
		Subject: "¡Yaf, juguemos! Tu cupo está reservado",
		Title:   "¡Yaf, juguemos!",
		Lines:   []string{"Tu pago está confirmado y tu cupo está reservado. ¡Nos vemos en la cancha!"},
		Match:   "Tu partido",
		Spot:    "mine",
		Button:  true,
		Note:    "¿No puedes ir? Pasa tu cupo a alguien desde la app. Si te sales hasta 24 horas antes, tu pago queda como saldo. Después, solo si el partido se llena o se cancela.",
	}
}

// claimedEmail is for the player who took a spot that somebody passed on.
func claimedEmail() email {
	return email{
		Subject: "¡Yaf, juguemos! El cupo es tuyo",
		Title:   "¡Yaf, juguemos!",
		Lines:   []string{"El cupo que te pasaron ya es tuyo y ya está pagado. ¡Nos vemos en la cancha!"},
		Match:   "Tu partido",
		Spot:    "mine",
		Button:  true,
		Note:    "¿No puedes ir? Pasa el cupo a alguien desde la app. Si te sales, el saldo que corresponda es para quien pagó el cupo.",
	}
}

// leftEmail is for a player who left on time. The credit goes to whoever paid.
func leftEmail(passed bool) email {
	credit := "Tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido."
	if passed {
		credit = "El pago volvió como saldo a quien te pasó el cupo."
	}
	return email{
		Subject: "Saliste del partido",
		Title:   "Saliste del partido",
		Lines:   []string{credit},
		Match:   "El partido que dejaste",
	}
}

func leftLateEmail(passed bool) email {
	credit := "Tu pago vuelve como saldo si el partido se llena o se cancela. Si se juega sin llenarse, no recuperas tu pago."
	if passed {
		credit = "El pago vuelve como saldo a quien te pasó el cupo si el partido se llena o se cancela. Si se juega sin llenarse, el pago no se devuelve."
	}
	return email{
		Subject: "Saliste del partido y tu cupo quedó libre",
		Title:   "Saliste del partido",
		Lines:   []string{"Tu cupo quedó libre.", credit},
		Match:   "El partido que dejaste",
		Spot:    "free",
		Button:  true,
		Note:    "¿Al final sí puedes? Mientras haya cupo, puedes volver sin pagar otra vez.",
	}
}

// takenEmail is for the player whose passed spot was taken.
func takenEmail(paid bool) email {
	credit := "Si el pago vuelve como saldo, será para quien lo hizo."
	if paid {
		credit = "El cupo lo pagaste tú. Si ese pago vuelve como saldo, será para ti."
	}
	return email{
		Subject: "Tu cupo ya tiene dueño",
		Title:   "Tu cupo ya tiene dueño",
		Lines:   []string{"Alguien tomó el cupo que pasaste, así que ya no estás en el partido.", credit},
		Match:   "El cupo que pasaste",
	}
}

// repaidEmail is for whoever paid a spot that was left late and sold again.
func repaidEmail(passed bool) email {
	reason := "Otra persona pagó el cupo que dejaste libre."
	match := "El partido que dejaste"
	if passed {
		match = "El cupo que pasaste"
		reason = "El cupo que pasaste quedó libre y otra persona lo pagó."
	}
	return email{
		Subject: "Tu pago volvió como saldo",
		Title:   "Tu pago volvió como saldo",
		Lines:   []string{reason, "Tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido."},
		Match:   match,
	}
}

// guestLeftEmail is for whoever paid a spot and passed it on, when the player
// who took it leaves on time.
func guestLeftEmail() email {
	return email{
		Subject: "Tu pago volvió como saldo",
		Title:   "Tu pago volvió como saldo",
		Lines: []string{"La persona que tomó el cupo que pasaste salió del partido.",
			"Tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido."},
		Match: "El cupo que pasaste",
	}
}

// noSpotEmail is for a player whose payment arrived too late for a spot. The
// reason comes from saveOrderToFirestore.
func noSpotEmail(reason error) email {
	e := email{
		Subject: "No pudimos reservar tu cupo",
		Title:   "No pudimos reservar tu cupo",
		Match:   "El partido que querías jugar",
	}
	why := "Lo sentimos. El partido se llenó antes de que llegara tu pago."
	switch {
	case errors.Is(reason, errNotOpenToBook):
		why = "Lo sentimos. El partido se canceló antes de que llegara tu pago."
	case errors.Is(reason, errAlreadyBooked):
		e.Subject = "Tu segundo pago quedó como saldo"
		e.Title = e.Subject
		e.Match = "Tu partido"
		why = "Ya tenías un cupo en este partido y lo mantienes."
	}
	e.Lines = []string{why, "Tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido."}
	return e
}

var emailPage = template.Must(template.New("email").Funcs(template.FuncMap{
	"title": func() template.CSS {
		return "font-family:Archivo,'Arial Black',Arial,sans-serif;font-weight:800;color:#0D2C3B"
	},
	"text": func() template.CSS {
		return "font-family:Figtree,Arial,Helvetica,sans-serif;font-size:16px;line-height:24px;color:#0D2C3B"
	},
	"table": func() template.HTMLAttr {
		return `role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"`
	},
}).Parse(`<!DOCTYPE html>
<html lang="es">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light">
<meta name="format-detection" content="telephone=no, date=no, address=no">
<title>{{.Title}}</title>
</head>
<body style="margin:0;padding:0;background:#BFE4EC">
<table {{table}} bgcolor="#BFE4EC"><tr><td align="center" style="padding:24px 12px">
<table {{table}} style="max-width:480px;text-align:left;{{text}}">
<tr><td style="padding:0 0 12px 8px;font-size:30px;line-height:48px;{{title}}">
<img src="https://yaf.com.ec/marca/icono-180.png" width="48" height="48" alt="Y" style="vertical-align:middle;border:0;margin-right:-6px;color:#C62A14">af</td></tr>
<tr><td bgcolor="#F7FBFC" style="padding:28px 24px 16px;background:#F7FBFC;border-radius:6px">
<h1 style="margin:0 0 16px;font-size:25px;line-height:31px;{{title}}">{{.Title}}</h1>
{{with .FirstName}}<p style="margin:0 0 12px">Hola, {{.}}:</p>{{end}}
{{range .Lines}}<p style="margin:0 0 12px">{{.}}</p>
{{end}}
{{- if or .When .Where}}
<p style="margin:20px 0 6px;font-weight:bold">{{.Match}}</p>
<table {{table}} bgcolor="#BFE4EC" style="margin:0 0 12px;background:#BFE4EC;border-radius:4px"><tr>
{{- if eq .Spot "mine"}}{{with .Initial}}
<td width="62" style="padding:14px 0 14px 14px">
<table role="presentation" width="62" cellpadding="0" cellspacing="0" border="0"><tr><td height="72" align="center" bgcolor="#0D2C3B" style="background:#0D2C3B;border:5px solid #FFFFFF;border-radius:4px;font-size:30px;line-height:62px;{{title}};color:#FFFFFF">{{.}}</td></tr></table></td>
{{- end}}{{end}}
{{- if eq .Spot "free"}}
<td width="62" style="padding:14px 0 14px 14px">
<table role="presentation" width="62" cellpadding="0" cellspacing="0" border="0"><tr><td height="72" align="center" bgcolor="#F7FBFC" style="background:#F7FBFC;border:2px dashed #C62A14;border-radius:4px;{{text}};font-size:14px;font-weight:bold;color:#C62A14">Libre</td></tr></table></td>
{{- end}}
<td style="padding:14px 16px;{{text}}"><strong>{{.When}}</strong><br>{{.Where}}</td>
</tr></table>
{{end -}}
{{with .Link}}<table {{table}} style="margin:0 0 16px"><tr><td align="center" bgcolor="#C62A14" style="background:#C62A14;border-radius:4px"><a href="{{.}}" style="display:block;padding:16px;{{text}};font-weight:bold;color:#FFFFFF;text-decoration:none">Ver el partido en la app</a></td></tr></table>
{{end}}{{with .Note}}<p style="margin:0 0 12px;font-size:14px;line-height:21px">{{.}}</p>
{{end}}</td></tr>
<tr><td style="padding:16px 8px 0;font-size:13px;line-height:19px">Te escribimos por un partido en Yaf.<br>
<a href="https://yaf.com.ec" style="color:#0D2C3B">yaf.com.ec</a></td></tr>
</table>
</td></tr></table>
</body>
</html>`))

// page writes the whole email. The template escapes every text, so names and
// places go in as they are.
func (e email) page(name, matchId, when, where string) (string, error) {
	first, initial, link := "", "", ""
	if words := strings.Fields(name); len(words) > 0 {
		first = words[0]
		initial = strings.ToUpper(string([]rune(first)[0]))
	}
	if e.Button && matchId != "" {
		link = "https://yaf.com.ec/redirection?id=" + url.QueryEscape(matchId)
	}
	var out strings.Builder
	err := emailPage.Execute(&out, struct {
		email
		FirstName, Initial, When, Where, Link string
	}{e, first, initial, when, where, link})
	return out.String(), err
}

// sendEmail writes to a player about a match. What it tells is already saved,
// so a failure is only logged. Without an address it does nothing.
func sendEmail(e email, to, name, matchId, when, where string) {
	if to == "" {
		return
	}
	html, err := e.page(name, matchId, when, where)
	if err == nil {
		err = deliver(to, e.Subject, html)
	}
	if err != nil {
		logFailure("email not sent", err, "match", matchId, "subject", e.Subject)
	}
}

// deliver hands an email to Resend. The tests replace it.
var deliver = func(to, subject, html string) error {
	_, err := resend.NewClient(os.Getenv("RESEND_API_KEY")).Emails.Send(&resend.SendEmailRequest{
		From:    emailSender(),
		To:      []string{to},
		Subject: subject,
		Html:    html,
	})
	return err
}

// emailSender is the "From" of every email, always with the name Yaf. Set
// RESEND_FROM once a domain is verified in Resend; the resend.dev address only
// works for testing.
func emailSender() string {
	address := "onboarding@resend.dev"
	if from := os.Getenv("RESEND_FROM"); from != "" {
		parsed, err := mail.ParseAddress(from)
		if err != nil {
			logFailure("RESEND_FROM is not an email address", err)
			return from
		}
		address = parsed.Address
	}
	return fmt.Sprintf("Yaf <%s>", address)
}

var (
	weekdays = []string{"Domingo", "Lunes", "Martes", "Miércoles", "Jueves", "Viernes", "Sábado"}
	months   = []string{"enero", "febrero", "marzo", "abril", "mayo", "junio",
		"julio", "agosto", "septiembre", "octubre", "noviembre", "diciembre"}
)

// dateText is "Sábado 2 de enero, 7:00 p. m." in Ecuador, like the app.
func dateText(start time.Time) string {
	local := start.In(ecuador)
	half := "a.\u00a0m."
	if local.Hour() >= 12 {
		half = "p.\u00a0m."
	}
	return fmt.Sprintf("%s %d de %s, %s\u00a0%s", weekdays[local.Weekday()], local.Day(),
		months[local.Month()-1], local.Format("3:04"), half)
}
