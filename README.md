![Laravel Go CCPA Minors](banners/laravel-go-ccpa-minors.png)

# Laravel Go CCPA Minors

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-ccpa-minors?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-ccpa-minors/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-ccpa-minors/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-ccpa-minors/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-ccpa-minors?style=flat-square)](LICENSE.md)

CCPA/CPRA minors (Cal. Civ. Code §1798.120(c)) for [Laravel for Go](https://go.laravel.com): keep the age from age checks that expire (never the document or birth date), never sell or share the personal information of a consumer under 16 without an opt-in (from the consumer at 13 to 15, from a verified parent or guardian under 13), optionally treat users with no age result as under 13, and guard routes with `EnsureVerifiedAdult`.

Go port of [jeffersongoncalves/laravel-ccpa-minors](https://github.com/jeffersongoncalves/laravel-ccpa-minors).

> Laravel for Go is in beta (0.x). This module follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-ccpa-minors
```

```go
import "github.com/jeffersongoncalves/laravel-go-ccpa-minors"

laravel.Options{
	Packages: []laravel.Package{ccpaminors.New()}, // 3 tables + ccpa:minors
}

route.Get("/adult-content", show).Middleware(ccpaminors.EnsureVerifiedAdult{})
```

| Env | Default | |
|---|---|---|
| `CCPA_MINORS_TREAT_UNKNOWN_AS_MINOR` | `false` | The law applies on actual knowledge of the age; turn on to treat unknown ages as under 13 |
| `CCPA_MINORS_VERIFY_URL` | | Where `EnsureVerifiedAdult` sends the others (empty: 403) |

The ages (`OptInAge` 16, `ParentAge` 13), reliable methods (OS and store signals, document, facial estimation, verifiable credential; never self-declaration) and how long each result is valid (30 days for signals, a year for the rest) are in `ccpaminors.Config`. The middleware finds the user with `auth.ID` as a `privacy.Subject` of kind `UserKind` (`User`).

## Usage

```go
minors := ccpaminors.From(r)
ana := privacy.NewSubject("User", user.ID)

minors.Assure(r, ana, 12, ccpaminors.Document, "idnow") // the age, never the document
minors.Age(r, &ana)                 // 12, known (reliable results win, the youngest counts)
minors.IsUnderOptInAge(r, &ana)     // under 16
minors.NeedsParent(r, &ana)         // under 13
minors.IsVerifiedAdult(r, &ana)

link, _ := ccpaminors.Link(r, ana, dad, "father", false)
ccpaminors.VerifyLink(r, &link)
minors.OptIn(r, ana, &link)         // under 13: the verified link of this minor's parent
minors.OptIn(r, teen, nil)          // 13 to 15: the consumer
ccpaminors.RevokeOptIn(r, teen)

minors.AllowsSaleOrSharing(r, &ana) // 16+, or under 16 with a valid opt-in
minors.WithoutOptIn(r)              // known under 16 without an opt-in
```

```bash
your-app ccpa:minors [--json]   # users under 16 without an opt-in
```

Errors come back as `error` (an age outside 0 to 130, an opt-in under 13 without a verified parent link, query errors). Differences from the PHP package: no Blade directive or facade; subjects are `privacy.Subject` values, not models; `Age` returns `(age, known, err)` instead of `null`.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
