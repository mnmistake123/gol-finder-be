package main

import (
	"errors"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testStart = time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC) // Saturday 19:00 in Ecuador

func TestEmailTexts(t *testing.T) {
	const back = "Tu pago ya está en tu saldo de Yaf. Puedes usarlo en otro partido."
	for name, test := range map[string]struct {
		email   email
		subject string
		says    []string
		never   []string
	}{
		"1-confirmado": {confirmedEmail(), "¡Yaf, juguemos! Tu cupo está reservado",
			[]string{"Tu pago está confirmado y tu cupo está reservado.", "hasta 24 horas antes, tu pago queda como saldo", "Ver el partido en la app", ">A</td>"}, []string{"Libre"}},
		"2-tomaste-un-cupo": {claimedEmail(), "¡Yaf, juguemos! El cupo es tuyo",
			[]string{"El cupo que te pasaron ya es tuyo y ya está pagado.", "es para quien pagó el cupo", "Ver el partido en la app"}, []string{"Tu pago", "tu pago"}},
		"3-saliste-a-tiempo": {leftEmail(false), "Saliste del partido",
			[]string{back, "El partido que dejaste"}, []string{"Ver el partido", "te pasó", "próximo"}},
		"4-saliste-a-tiempo-cupo-pasado": {leftEmail(true), "Saliste del partido",
			[]string{"El pago volvió como saldo a quien te pasó el cupo."}, []string{"tu saldo"}},
		"5-saliste-tarde": {leftLateEmail(false), "Saliste del partido y tu cupo quedó libre",
			[]string{"Tu pago vuelve como saldo si el partido se llena o se cancela.", "no recuperas tu pago", "Libre", "volver sin pagar otra vez", "Ver el partido en la app"}, []string{"ya está en tu saldo"}},
		"6-saliste-tarde-cupo-pasado": {leftLateEmail(true), "Saliste del partido y tu cupo quedó libre",
			[]string{"El pago vuelve como saldo a quien te pasó el cupo si el partido se llena o se cancela.", "el pago no se devuelve"}, []string{"Tu pago", "tu pago"}},
		"7-tomaron-tu-cupo": {takenEmail(true), "Tu cupo ya tiene dueño",
			[]string{"ya no estás en el partido", "será para ti"}, []string{"Ver el partido"}},
		"8-tomaron-tu-cupo-no-pagaste": {takenEmail(false), "Tu cupo ya tiene dueño",
			[]string{"será para quien lo hizo"}, []string{"para ti"}},
		"9-pago-volvio": {repaidEmail(false), "Tu pago volvió como saldo",
			[]string{"Otra persona pagó el cupo que dejaste libre.", back}, []string{"que pasaste"}},
		"10-pago-volvio-cupo-pasado": {repaidEmail(true), "Tu pago volvió como saldo",
			[]string{"El cupo que pasaste quedó libre y otra persona lo pagó.", back}, []string{"dejaste"}},
		"18-salio-tu-invitado": {guestLeftEmail(), "Tu pago volvió como saldo",
			[]string{"La persona que tomó el cupo que pasaste salió del partido.", back}, []string{"Ver el partido"}},
		"19-sin-cupo-lleno": {noSpotEmail(errMatchFull), "No pudimos reservar tu cupo",
			[]string{"El partido se llenó antes de que llegara tu pago.", back}, []string{"canceló", "Ver el partido"}},
		"20-sin-cupo-cancelado": {noSpotEmail(errNotOpenToBook), "No pudimos reservar tu cupo",
			[]string{"El partido se canceló antes de que llegara tu pago.", back}, []string{"llenó"}},
		"21-pago-dos-veces": {noSpotEmail(errAlreadyBooked), "Tu segundo pago quedó como saldo",
			[]string{"Ya tenías un cupo en este partido y lo mantienes.", back}, []string{"No pudimos"}},
	} {
		t.Run(name, func(t *testing.T) {
			page, err := test.email.page("Ana Pérez", "m1", dateText(testStart), "Cancha La Floresta, Av. Coruña y Toledo")
			if err != nil {
				t.Fatal(err)
			}
			// To look at them: EMAILS_TO=/some/folder go test -run TestEmailTexts
			if folder := os.Getenv("EMAILS_TO"); folder != "" {
				if err := os.WriteFile(filepath.Join(folder, name+".html"), []byte(page), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if test.email.Subject != test.subject {
				t.Errorf("subject %q, want %q", test.email.Subject, test.subject)
			}
			text := html.UnescapeString(page)
			if test.email.Match == "" {
				t.Error("does not say which match it is")
			}
			for _, want := range append(test.says, test.email.Match+"</p>", "Hola, Ana:", "Sábado 2 de enero, 7:00\u00a0p.\u00a0m.", "Cancha La Floresta") {
				if !strings.Contains(text, want) {
					t.Errorf("does not say %q", want)
				}
			}
			for _, wrong := range append(test.never, "GolFinder", "reembols", "ZgotmplZ") {
				if strings.Contains(text, wrong) {
					t.Errorf("says %q", wrong)
				}
			}
		})
	}
}

func TestEmailEscapesWhatPeopleWrite(t *testing.T) {
	page, err := confirmedEmail().page(`<b>Ana</b>`, `m1"&x=<`, "hoy", `<script>alert("x")</script>`)
	if err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []string{"<b>", "<script>", `m1"`} {
		if strings.Contains(page, wrong) {
			t.Errorf("%q was not escaped", wrong)
		}
	}
	nobody, err := confirmedEmail().page("", "", "hoy", "aquí")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(nobody, "Hola") || strings.Contains(nobody, "Ver el partido") {
		t.Error("greets nobody, or links to no match")
	}
}

func TestDateText(t *testing.T) {
	for _, test := range []struct {
		at   time.Time
		want string
	}{
		{testStart, "Sábado 2 de enero, 7:00\u00a0p.\u00a0m."},
		{time.Date(2026, 9, 16, 5, 5, 0, 0, time.UTC), "Miércoles 16 de septiembre, 12:05\u00a0a.\u00a0m."},
		{time.Date(2026, 12, 31, 17, 30, 0, 0, time.UTC), "Jueves 31 de diciembre, 12:30\u00a0p.\u00a0m."},
	} {
		if got := dateText(test.at); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

func TestEmailSender(t *testing.T) {
	for from, want := range map[string]string{
		"":                                 "Yaf <onboarding@resend.dev>",
		"hola@example.com":                 "Yaf <hola@example.com>",
		"GolFinder <partidos@example.com>": "Yaf <partidos@example.com>",
	} {
		t.Setenv("RESEND_FROM", from)
		if got := emailSender(); got != want {
			t.Errorf("RESEND_FROM %q sends as %q, want %q", from, got, want)
		}
	}
}

// Needs the emulators, see spot_test.go. Nothing is sent: deliver is replaced.
func TestWhoGetsWhichEmail(t *testing.T) {
	w := newWorld(t, "2", 5*time.Hour)
	var sent []string
	real := deliver
	defer func() { deliver = real }()
	deliver = func(to, subject, page string) error {
		text := html.UnescapeString(page)
		who := "owner"
		if strings.Contains(text, "quien te pasó el cupo") || strings.Contains(text, "quien pagó el cupo") {
			who = "guest"
		}
		if !strings.Contains(text, "7:00\u00a0p.\u00a0m.") {
			t.Errorf("%q has no date", subject)
		}
		sent = append(sent, strings.TrimPrefix(to, w.match+"_")+": "+subject+" ("+who+")")
		return errors.New("a failed email must not change the answer")
	}
	expect := func(want ...string) {
		t.Helper()
		if strings.Join(sent, "\n") != strings.Join(want, "\n") {
			t.Errorf("sent:\n%s\nwant:\n%s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
		}
		sent = nil
	}
	// The next 7:00 p. m. in Ecuador, at least a day away or not.
	at := func(late bool) time.Time {
		now := time.Now().In(ecuador)
		start := time.Date(now.Year(), now.Month(), now.Day(), 19, 0, 0, 0, ecuador)
		for !start.After(now) || (!late && start.Before(now.Add(lateWindow))) {
			start = start.AddDate(0, 0, 1)
		}
		return start
	}
	move := func(late bool) {
		w.set("Grounds/"+w.match, map[string]interface{}{
			"status": "Active", "Players": "2", "Fee": "3", "GameTimestamp": at(late),
		})
	}
	for _, name := range []string{"ana", "leo", "noa"} {
		w.set("Users/"+w.id(name), map[string]interface{}{"name": name, "email": w.id(name)})
		w.set("UserBalance/"+w.id(name), map[string]interface{}{"userId": w.id(name), "balance": 1000})
	}
	pay := func(name string) {
		t.Helper()
		code, text := w.call(handlePayWithCredit, name, map[string]interface{}{"matchId": w.match})
		w.expect(code, text, 200, "true")
	}
	leave := func(name string) {
		t.Helper()
		docs, err := activeBookings(w.match).Documents(w.ctx).GetAll()
		w.must(err)
		code, text := w.call(handleRemoveFromMatch, name, map[string]interface{}{
			"matchId": w.match, "intentId": ownRecord(docs, w.id(name)).Ref.ID, "acceptLate": true})
		w.expect(code, text, 200, "success")
	}
	pass := func(from, to string) {
		t.Helper()
		token, err := shareSpot(w.ctx, w.id(from), w.match, false)
		w.must(err)
		code, text := w.call(handleClaimSpot, to, map[string]interface{}{"token": token})
		w.expect(code, text, 200, "true")
	}

	move(false)
	pay("ana")
	expect("ana: ¡Yaf, juguemos! Tu cupo está reservado (owner)")
	leave("ana")
	expect("ana: Saliste del partido (owner)")

	pay("ana")
	sent = nil
	pass("ana", "leo")
	expect("leo: ¡Yaf, juguemos! El cupo es tuyo (guest)", "ana: Tu cupo ya tiene dueño (owner)")
	leave("leo")
	expect("leo: Saliste del partido (guest)", "ana: Tu pago volvió como saldo (owner)")

	move(true)
	pay("ana")
	pass("ana", "leo")
	sent = nil
	leave("leo")
	expect("leo: Saliste del partido y tu cupo quedó libre (guest)")
	pay("noa")
	sent = nil
	w.pay("sol") // fills the match, so the payment of Ana comes back
	expect("ana: Tu pago volvió como saldo (owner)")

	// Payments by card that arrive too late. Stripe can tell the same one twice.
	card := func(name, payment string) {
		t.Helper()
		confirmed, err := saveOrderToFirestore(w.ctx, w.id(name), w.match, w.id(name), name, 300, time.Now(), w.id(payment))
		w.must(err)
		if confirmed {
			t.Errorf("%s got a spot", name)
		}
	}
	card("eva", "pi_eva")
	card("eva", "pi_eva")
	expect("eva: No pudimos reservar tu cupo (owner)")
	w.credit("eva", 300)
	card("noa", "pi_noa")
	expect("noa: Tu segundo pago quedó como saldo (owner)")
	w.set("Grounds/"+w.match, map[string]interface{}{"status": "Canceled", "Players": "2", "GameTimestamp": at(true)})
	card("eva", "pi_eva2")
	expect("eva: No pudimos reservar tu cupo (owner)")
	w.playing(2)
}
