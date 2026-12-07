// Package ccpaminors is CCPA/CPRA minors (Cal. Civ. Code §1798.120(c)) for Laravel for Go: keep
// the age from age checks that expire (never the document or birth date), never sell or share the
// personal information of a consumer under 16 without an opt-in (from the consumer at 13 to 15,
// from a verified parent or guardian under 13), optionally treat users with no age result as
// under 13, and guard routes with EnsureVerifiedAdult.
package ccpaminors

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/schema"
	"go.laravel.com/web"

	"github.com/jeffersongoncalves/laravel-go-privacy"
)

// AssuranceMethod is how an age was checked.
type AssuranceMethod string

const (
	// SelfDeclaration is never a reliable age check.
	SelfDeclaration AssuranceMethod = "self_declaration"
	// OSSignal is the operating system's age signal.
	OSSignal AssuranceMethod = "os_signal"
	// StoreSignal is the app store's age signal.
	StoreSignal          AssuranceMethod = "store_signal"
	Document             AssuranceMethod = "document"
	FacialEstimation     AssuranceMethod = "facial_estimation"
	VerifiableCredential AssuranceMethod = "verifiable_credential"
	// Guardian is the age stated by a linked, verified guardian.
	Guardian AssuranceMethod = "guardian"
)

// Config is the package config.
type Config struct {
	// OptInAge: below it, no sale or sharing without an opt-in. Default 16 (§1798.120(c)).
	OptInAge int
	// ParentAge: below it, the opt-in must come from a parent or guardian. Default 13.
	ParentAge int
	// ReliableMethods count as reliable age checks. Never self-declaration.
	ReliableMethods []AssuranceMethod
	// ValidFor is how long a result stays valid, per method (missing or zero = forever).
	ValidFor map[AssuranceMethod]privacy.Period
	// TreatUnknownAsMinor (CCPA_MINORS_TREAT_UNKNOWN_AS_MINOR, default false): the law applies on
	// actual knowledge of the age (willful disregard counts). Turn it on to treat users with no
	// age result as under 13, e.g. for a service directed to children.
	TreatUnknownAsMinor bool
	// VerifyURL (CCPA_MINORS_VERIFY_URL) is where EnsureVerifiedAdult sends users; empty = 403.
	VerifyURL string
	// UserKind is the privacy.Subject kind of the logged-in user (auth.ID) in the middleware;
	// default User.
	UserKind string
}

// DefaultConfig is the statute's ages and one-year (30-day for signals) results.
func DefaultConfig() Config {
	return Config{
		OptInAge:        16,
		ParentAge:       13,
		ReliableMethods: []AssuranceMethod{OSSignal, StoreSignal, Document, FacialEstimation, VerifiableCredential},
		ValidFor: map[AssuranceMethod]privacy.Period{
			SelfDeclaration: privacy.Years(1), OSSignal: privacy.Days(30), StoreSignal: privacy.Days(30),
			Document: privacy.Years(1), FacialEstimation: privacy.Years(1), VerifiableCredential: privacy.Years(1),
			Guardian: privacy.Years(1),
		},
		UserKind: "User",
	}
}

// Package registers the migration and ccpa:minors.
type Package struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. configure runs after the env vars.
func New(configure ...func(cfg *Config)) *Package {
	p := &Package{configure: configure, config: DefaultConfig()}
	for _, c := range configure {
		c(&p.config)
	}
	return p
}

// Register reads CCPA_MINORS_*, adds the migration, the command and the service.
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := DefaultConfig()
	cfg.TreatUnknownAsMinor = app.Env().Bool("CCPA_MINORS_TREAT_UNKNOWN_AS_MINOR", false)
	cfg.VerifyURL = app.Env().String("CCPA_MINORS_VERIFY_URL", "")
	for _, c := range p.configure {
		c(&cfg)
	}
	p.config = cfg
	app.Services(p)
	app.Migrations(Migrations...)
	app.Commands(&MinorsCommand{})
	return nil
}

// From resolves the registered service.
func From(ctx context.Context) *Package { return laravel.ServicesOf[*Package](ctx) }

func now(ctx context.Context) time.Time { return date.Now(ctx).UTC() }

// AgeAssurance is one age check: the age at AssuredAt, never what was used to reach it (data
// minimization, §1798.100(c)).
type AgeAssurance struct {
	ID          int64
	SubjectType string
	SubjectID   string
	Age         int
	Method      AssuranceMethod
	Provider    *string
	AssuredAt   time.Time
	ExpiresAt   *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (AgeAssurance) TableName() string { return "ccpa_age_assurances" }

// CurrentAge is the checked age plus the whole years since the check (a lower bound).
func (a AgeAssurance) CurrentAge(at time.Time) int {
	then, at := a.AssuredAt.UTC(), at.UTC()
	years := at.Year() - then.Year()
	if at.Month() < then.Month() || (at.Month() == then.Month() && at.Day() < then.Day()) {
		years--
	}
	return a.Age + max(years, 0)
}

func (a AgeAssurance) valid(at time.Time) bool { return a.ExpiresAt == nil || a.ExpiresAt.After(at) }

// GuardianLink links a minor's account to a parent or guardian, who opts in for consumers under
// 13. Only a verified, unrevoked link counts.
type GuardianLink struct {
	ID           int64
	MinorType    string
	MinorID      string
	GuardianType string
	GuardianID   string
	Relationship *string
	VerifiedAt   *time.Time
	RevokedAt    *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (GuardianLink) TableName() string { return "ccpa_guardian_links" }

func (l GuardianLink) IsActive() bool { return l.VerifiedAt != nil && l.RevokedAt == nil }

// VerifyLink marks the link as verified with reasonable efforts.
func VerifyLink(ctx context.Context, l *GuardianLink) error {
	return model.Update(ctx, l, db.Values{"verified_at": now(ctx)})
}

// RevokeLink revokes the link.
func RevokeLink(ctx context.Context, l *GuardianLink) error {
	return model.Update(ctx, l, db.Values{"revoked_at": now(ctx)})
}

// OptIn is the affirmative authorization to sell or share the personal information of a consumer
// under 16: from the consumer at 13 to 15, from a parent or guardian under 13.
type OptIn struct {
	ID          int64
	SubjectType string
	SubjectID   string
	// GuardianLinkID is nil when the consumer opted in; the guardian link when a parent did.
	GuardianLinkID *int64
	OptedInAt      time.Time
	RevokedAt      *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (OptIn) TableName() string { return "ccpa_minor_opt_ins" }

func (o OptIn) ByParent() bool { return o.GuardianLinkID != nil }

// Assure records the result of an age check. Pass the age, never the document; provider may be
// empty.
func (p *Package) Assure(ctx context.Context, subject privacy.Subject, age int, method AssuranceMethod, provider string) (AgeAssurance, error) {
	if age < 0 || age > 130 {
		return AgeAssurance{}, fmt.Errorf("ccpaminors: invalid age [%d]", age)
	}
	at := now(ctx)
	a := AgeAssurance{SubjectType: subject.Kind, SubjectID: subject.ID, Age: age, Method: method, AssuredAt: at}
	if provider != "" {
		a.Provider = &provider
	}
	if period := p.config.ValidFor[method]; !period.IsZero() {
		expires := at.AddDate(period.Years, period.Months, period.Days)
		a.ExpiresAt = &expires
	}
	err := model.Create(ctx, &a)
	return a, err
}

// decide returns the subject's age (-1 = unknown) and whether a reliable method backs it.
// Reliable results outweigh self-declaration; among the counted results, the youngest wins (the
// most protective reading).
func (p *Package) decide(ctx context.Context, subject *privacy.Subject) (int, bool, error) {
	if subject == nil {
		return -1, false, nil
	}
	all, err := model.Query[AgeAssurance]().WhereEq("subject_type", subject.Kind).WhereEq("subject_id", subject.ID).Get(ctx)
	if err != nil {
		return -1, false, err
	}
	at := now(ctx)
	var valid, reliable []AgeAssurance
	for _, a := range all {
		if !a.valid(at) {
			continue
		}
		valid = append(valid, a)
		if slices.Contains(p.config.ReliableMethods, a.Method) {
			reliable = append(reliable, a)
		}
	}
	counted := valid
	if reliable != nil {
		counted = reliable
	}
	age := -1
	for _, a := range counted {
		if current := a.CurrentAge(at); age < 0 || current < age {
			age = current
		}
	}
	return age, reliable != nil, nil
}

// Age is the subject's current age; known is false for nil or no valid result.
func (p *Package) Age(ctx context.Context, subject *privacy.Subject) (age int, known bool, err error) {
	age, _, err = p.decide(ctx, subject)
	return age, age >= 0, err
}

// IsVerifiedAdult reports that a reliable method says 18 or more.
func (p *Package) IsVerifiedAdult(ctx context.Context, subject *privacy.Subject) (bool, error) {
	age, reliable, err := p.decide(ctx, subject)
	return reliable && age >= 18, err
}

func (p *Package) below(ctx context.Context, subject *privacy.Subject, limit int) (bool, error) {
	age, known, err := p.Age(ctx, subject)
	if !known {
		return p.config.TreatUnknownAsMinor, err
	}
	return age < limit, err
}

// IsUnderOptInAge reports a subject known to be under 16 (or unknown, when TreatUnknownAsMinor).
func (p *Package) IsUnderOptInAge(ctx context.Context, subject *privacy.Subject) (bool, error) {
	return p.below(ctx, subject, p.config.OptInAge)
}

// NeedsParent reports a subject under 13: only a parent or guardian can opt in (§1798.120(c)).
func (p *Package) NeedsParent(ctx context.Context, subject *privacy.Subject) (bool, error) {
	return p.below(ctx, subject, p.config.ParentAge)
}

func activeLinks(minor privacy.Subject) *model.Builder[GuardianLink] {
	return model.Query[GuardianLink]().WhereEq("minor_type", minor.Kind).WhereEq("minor_id", minor.ID).
		WhereNotNull("verified_at").WhereNull("revoked_at")
}

// HasGuardian reports an active guardian link.
func HasGuardian(ctx context.Context, minor privacy.Subject) (bool, error) {
	return activeLinks(minor).Exists(ctx)
}

// Link links a minor to their parent or guardian. Only a verified link counts (or call
// VerifyLink once checked).
func Link(ctx context.Context, minor, guardian privacy.Subject, relationship string, verified bool) (GuardianLink, error) {
	l := GuardianLink{MinorType: minor.Kind, MinorID: minor.ID, GuardianType: guardian.Kind, GuardianID: guardian.ID}
	if relationship != "" {
		l.Relationship = &relationship
	}
	if verified {
		at := now(ctx)
		l.VerifiedAt = &at
	}
	err := model.Create(ctx, &l)
	return l, err
}

// Guardians returns the minor's active guardians.
func Guardians(ctx context.Context, minor privacy.Subject) ([]privacy.Subject, error) {
	links, err := activeLinks(minor).Get(ctx)
	guardians := make([]privacy.Subject, len(links))
	for i, l := range links {
		guardians[i] = privacy.Subject{Kind: l.GuardianType, ID: l.GuardianID}
	}
	return guardians, err
}

// ErrNeedsParent is returned when a consumer under 13 opts in without an active guardian link
// of their own.
var ErrNeedsParent = errors.New("ccpaminors: consumers under 13 need the opt-in of a verified parent or guardian (Cal. Civ. Code §1798.120(c))")

// OptIn opts in to the sale and sharing of a minor's personal information. From 13 to 15 the
// consumer opts in (byParent nil); under 13 pass the verified guardian link of the parent who
// authorizes it.
func (p *Package) OptIn(ctx context.Context, subject privacy.Subject, byParent *GuardianLink) (OptIn, error) {
	needs, err := p.NeedsParent(ctx, &subject)
	if err != nil {
		return OptIn{}, err
	}
	if needs && (byParent == nil || !byParent.IsActive() || byParent.MinorType != subject.Kind || byParent.MinorID != subject.ID) {
		return OptIn{}, ErrNeedsParent
	}
	o := OptIn{SubjectType: subject.Kind, SubjectID: subject.ID, OptedInAt: now(ctx)}
	if byParent != nil {
		o.GuardianLinkID = &byParent.ID
	}
	err = model.Create(ctx, &o)
	return o, err
}

func activeOptIns(subject privacy.Subject) *model.Builder[OptIn] {
	return model.Query[OptIn]().WhereEq("subject_type", subject.Kind).WhereEq("subject_id", subject.ID).WhereNull("revoked_at")
}

// RevokeOptIn takes the consumer's (or the parent's) opt-in back.
func RevokeOptIn(ctx context.Context, subject privacy.Subject) error {
	_, err := activeOptIns(subject).Update(ctx, db.Values{"revoked_at": now(ctx)})
	return err
}

// HasOptedIn reports a valid opt-in. A consumer's own opt-in no longer counts if they turn out
// to be under 13.
func (p *Package) HasOptedIn(ctx context.Context, subject privacy.Subject) (bool, error) {
	latest, err := activeOptIns(subject).OrderByDesc("id").First(ctx)
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if latest.ByParent() {
		return true, nil
	}
	needs, err := p.NeedsParent(ctx, &subject)
	return !needs, err
}

// AllowsSaleOrSharing reports whether you may sell or share this consumer's personal
// information as far as their age goes: 16 or older, or under 16 with a valid opt-in.
func (p *Package) AllowsSaleOrSharing(ctx context.Context, subject *privacy.Subject) (bool, error) {
	if subject == nil {
		return !p.config.TreatUnknownAsMinor, nil
	}
	under, err := p.IsUnderOptInAge(ctx, subject)
	if err != nil || !under {
		return !under, err
	}
	return p.HasOptedIn(ctx, *subject)
}

// WithoutOptIn lists the subjects known to be under 16 without a valid opt-in: do not sell or
// share their information.
func (p *Package) WithoutOptIn(ctx context.Context) ([]privacy.Subject, error) {
	// ponytail: loads every result; paginate by subject if the table grows large.
	all, err := model.Query[AgeAssurance]().OrderBy("id").Get(ctx)
	if err != nil {
		return nil, err
	}
	at := now(ctx)
	var subjects []privacy.Subject
	for _, a := range all {
		s := privacy.Subject{Kind: a.SubjectType, ID: a.SubjectID}
		if a.valid(at) && !slices.Contains(subjects, s) {
			subjects = append(subjects, s)
		}
	}
	missing := []privacy.Subject{}
	for _, s := range subjects {
		under, err := p.IsUnderOptInAge(ctx, &s)
		if err != nil {
			return nil, err
		}
		if !under {
			continue
		}
		opted, err := p.HasOptedIn(ctx, s)
		if err != nil {
			return nil, err
		}
		if !opted {
			missing = append(missing, s)
		}
	}
	return missing, nil
}

func (p *Package) user(r *web.Request) *privacy.Subject {
	id := auth.ID(r)
	if id == "" {
		return nil
	}
	return &privacy.Subject{Kind: p.config.UserKind, ID: id}
}

// EnsureVerifiedAdult lets only reliably verified adults through: the others go to
// CCPA_MINORS_VERIFY_URL, or get a 403.
type EnsureVerifiedAdult struct{}

func (EnsureVerifiedAdult) Handle(r *web.Request, next web.Next) *web.Response {
	p := From(r)
	adult, err := p.IsVerifiedAdult(r, p.user(r))
	if err != nil {
		return web.Fail(err)
	}
	if adult {
		return next(r)
	}
	if p.config.VerifyURL != "" && !r.WantsJSON() {
		return web.Redirect(p.config.VerifyURL)
	}
	return web.Abortf(http.StatusForbidden, "Age verification required.")
}

// Row is one row of ccpa:minors.
type Row struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Age     int    `json:"age"`
	OptInBy string `json:"opt_in_by"`
}

// MinorsCommand is ccpa:minors [--json]: users known to be under 16 without an opt-in.
type MinorsCommand struct{ json bool }

func (*MinorsCommand) Name() string { return "ccpa:minors" }
func (*MinorsCommand) Description() string {
	return "List users known to be under 16 without an opt-in: do not sell or share their personal information"
}
func (c *MinorsCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.json, "json", false, "Print JSON")
}
func (c *MinorsCommand) Run(ctx context.Context, out *console.Console) error {
	p := From(ctx)
	subjects, err := p.WithoutOptIn(ctx)
	if err != nil {
		return err
	}
	rows := []Row{}
	for _, s := range subjects {
		age, _, err := p.Age(ctx, &s)
		if err != nil {
			return err
		}
		parent, err := p.NeedsParent(ctx, &s)
		if err != nil {
			return err
		}
		by := "consumer"
		if parent {
			by = "parent"
		}
		rows = append(rows, Row{Type: s.Kind, ID: s.ID, Age: age, OptInBy: by})
	}
	if c.json {
		b, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			return err
		}
		out.Line(string(b))
		return nil
	}
	out.Linef("%d user(s) under 16 without an opt-in.", len(rows))
	for _, row := range rows {
		out.Linef("  %s#%s age %d opt-in by %s", row.Type, row.ID, row.Age, row.OptInBy)
	}
	return nil
}

// Migrations creates ccpa_age_assurances, ccpa_guardian_links and ccpa_minor_opt_ins.
var Migrations = []db.Migration{{Name: "2026_12_07_200200_create_ccpa_minors_tables", Run: func(ctx context.Context) error {
	return errors.Join(
		schema.Create(ctx, "ccpa_age_assurances", func(t *schema.Blueprint) {
			t.ID()
			t.String("subject_type")
			t.String("subject_id")
			t.SmallInteger("age")
			t.String("method").Length(30)
			t.String("provider").Nullable()
			t.Timestamp("assured_at")
			t.Timestamp("expires_at").Nullable()
			t.Timestamps()
			t.Index("subject_type", "subject_id")
		}),
		schema.Create(ctx, "ccpa_guardian_links", func(t *schema.Blueprint) {
			t.ID()
			t.String("minor_type")
			t.String("minor_id")
			t.String("guardian_type")
			t.String("guardian_id")
			t.String("relationship").Nullable()
			t.Timestamp("verified_at").Nullable()
			t.Timestamp("revoked_at").Nullable()
			t.Timestamps()
			t.Index("minor_type", "minor_id")
			t.Index("guardian_type", "guardian_id")
		}),
		schema.Create(ctx, "ccpa_minor_opt_ins", func(t *schema.Blueprint) {
			t.ID()
			t.String("subject_type")
			t.String("subject_id")
			t.BigInteger("guardian_link_id").Nullable()
			t.Timestamp("opted_in_at")
			t.Timestamp("revoked_at").Nullable()
			t.Timestamps()
			t.Index("subject_type", "subject_id")
		}),
	)
}}}
