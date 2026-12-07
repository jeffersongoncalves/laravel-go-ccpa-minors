package ccpaminors_test

import (
	"context"
	"slices"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/jeffersongoncalves/laravel-go-ccpa-minors"
	"github.com/jeffersongoncalves/laravel-go-privacy"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newApp(t *testing.T, treatUnknown string) (*laraveltest.Client, context.Context, *ccpaminors.Package) {
	client := laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{ccpaminors.New()},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/adults", func(*web.Request) *web.Response { return web.Text("hello") }).
				Middleware(ccpaminors.EnsureVerifiedAdult{})
		}},
	}, laraveltest.Env(map[string]string{"DATABASE_URL": "sqlite::memory:", "CCPA_MINORS_TREAT_UNKNOWN_AS_MINOR": treatUnknown}),
		laraveltest.RefreshDatabase)
	ctx := client.Context()
	return client, ctx, ccpaminors.From(ctx)
}

func TestCurrentAgeCountsWholeYears(t *testing.T) {
	a := ccpaminors.AgeAssurance{Age: 12, AssuredAt: time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)}
	if got := a.CurrentAge(time.Date(2026, 6, 9, 0, 0, 0, 0, time.UTC)); got != 13 {
		t.Errorf("age = %d", got)
	}
	if got := a.CurrentAge(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)); got != 14 {
		t.Errorf("age = %d", got)
	}
}

func TestOptInByAgeAndParent(t *testing.T) {
	client, ctx, minors := newApp(t, "false")
	ana, dad, teen, bob := privacy.NewSubject("User", 1), privacy.NewSubject("User", 2),
		privacy.NewSubject("User", 3), privacy.NewSubject("User", 4)

	if _, known, _ := minors.Age(ctx, &ana); known {
		t.Error("unknown age")
	}
	if must(minors.NeedsParent(ctx, &ana)) {
		t.Error("actual knowledge only")
	}
	if !must(minors.AllowsSaleOrSharing(ctx, &ana)) || !must(minors.AllowsSaleOrSharing(ctx, nil)) {
		t.Error("unknown allows")
	}
	if _, err := minors.Assure(ctx, ana, 131, ccpaminors.Document, ""); err == nil {
		t.Error("invalid age")
	}

	must(minors.Assure(ctx, ana, 30, ccpaminors.SelfDeclaration, ""))
	must(minors.Assure(ctx, ana, 12, ccpaminors.Document, "idnow"))
	if age, _, _ := minors.Age(ctx, &ana); age != 12 {
		t.Errorf("reliable result wins: age = %d", age)
	}
	if !must(minors.NeedsParent(ctx, &ana)) || must(minors.AllowsSaleOrSharing(ctx, &ana)) {
		t.Error("under 13")
	}
	if _, err := minors.OptIn(ctx, ana, nil); err == nil {
		t.Error("under 13 needs a parent")
	}

	pending := must(ccpaminors.Link(ctx, ana, dad, "father", false))
	if _, err := minors.OptIn(ctx, ana, &pending); err == nil {
		t.Error("unverified link")
	}
	other := must(ccpaminors.Link(ctx, teen, dad, "", true))
	if _, err := minors.OptIn(ctx, ana, &other); err == nil {
		t.Error("another minor's link")
	}
	ok(t, ccpaminors.VerifyLink(ctx, &pending))
	if !slices.Equal(must(ccpaminors.Guardians(ctx, ana)), []privacy.Subject{dad}) {
		t.Error("guardians")
	}
	must(minors.OptIn(ctx, ana, &pending))
	if !must(minors.AllowsSaleOrSharing(ctx, &ana)) {
		t.Error("parent opted in")
	}

	must(minors.Assure(ctx, teen, 14, ccpaminors.OSSignal, ""))
	if !must(minors.IsUnderOptInAge(ctx, &teen)) || must(minors.NeedsParent(ctx, &teen)) {
		t.Error("teen")
	}
	if !slices.Equal(must(minors.WithoutOptIn(ctx)), []privacy.Subject{teen}) {
		t.Error("teen without opt-in")
	}
	client.Command("ccpa:minors").AssertSuccessful().AssertOutputContains("1 user(s) under 16 without an opt-in.").
		AssertOutputContains("opt-in by consumer")
	must(minors.OptIn(ctx, teen, nil))
	if !must(minors.HasOptedIn(ctx, teen)) || len(must(minors.WithoutOptIn(ctx))) != 0 {
		t.Error("teen opted in")
	}
	ok(t, ccpaminors.RevokeOptIn(ctx, teen))
	if must(minors.AllowsSaleOrSharing(ctx, &teen)) {
		t.Error("revoked")
	}

	must(minors.Assure(ctx, bob, 12, ccpaminors.SelfDeclaration, ""))
	if !must(minors.NeedsParent(ctx, &bob)) {
		t.Error("self-declared 12")
	}
	must(minors.Assure(ctx, bob, 40, ccpaminors.VerifiableCredential, ""))
	if !must(minors.IsVerifiedAdult(ctx, &bob)) || !must(minors.AllowsSaleOrSharing(ctx, &bob)) {
		t.Error("verified adult")
	}

	client.Get("/adults").AssertStatus(403)
}

func TestUnknownAgeCountsAsUnder13WhenConfigured(t *testing.T) {
	_, ctx, minors := newApp(t, "true")
	ana := privacy.NewSubject("User", 1)
	if !must(minors.NeedsParent(ctx, &ana)) || must(minors.AllowsSaleOrSharing(ctx, &ana)) || must(minors.AllowsSaleOrSharing(ctx, nil)) {
		t.Error("unknown is under 13")
	}
}

func TestOwnOptInStopsCountingUnder13(t *testing.T) {
	_, ctx, minors := newApp(t, "false")
	teen := privacy.NewSubject("User", 1)
	must(minors.Assure(ctx, teen, 14, ccpaminors.SelfDeclaration, ""))
	must(minors.OptIn(ctx, teen, nil))
	if !must(minors.HasOptedIn(ctx, teen)) {
		t.Error("opted in")
	}
	must(minors.Assure(ctx, teen, 12, ccpaminors.Document, ""))
	if must(minors.HasOptedIn(ctx, teen)) {
		t.Error("now known to be under 13")
	}
}
