// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	oidc "github.com/coreos/go-oidc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
	"golang.org/x/oauth2"
)

// sailorTokenCookie is the cookie v0's OIDC callback sets on success. Kept
// under this exact name because the console reads it by name, not via any
// response body field.
const sailorTokenCookie = "__sailor_token"

// oidcProviderTimeout bounds every call out to the identity provider --
// discovery, code exchange, and ID-token verification all cross the network
// to a third party, so this gets more headroom than DefaultStoreTimeout's
// budget for a purely internal storage call.
const oidcProviderTimeout = 15 * time.Second

// AuthOIDCHandler redirects the caller to the configured identity provider's
// authorization endpoint.
//
// UNAUTHENTICATED by design, like AuthBasicHandler: this is where a session
// begins, before any sailor token exists to present.
func (c *Core) AuthOIDCHandler(ctx *fasthttp.RequestCtx) {
	fp := ctx.QueryArgs().Peek("fp")
	if len(fp) == 0 {
		// v0's own status code for this branch, preserved as-is: a missing
		// caller identifier reads as a client error, but the recorded
		// contract is 500.
		c.fail(ctx, http.StatusInternalServerError, "unknown caller")
		return
	}

	oidcCfg, present, err := c.oidcSetting()
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	if !present {
		c.fail(ctx, http.StatusNotFound, "oidc sailor settings not present")
		return
	}

	// Deliberately NOT derived from ctx (*fasthttp.RequestCtx): its Done()
	// panics outright when not created by a running server, and every
	// go-oidc/oauth2 call below threads this through to an http.Client that
	// will inspect cancellation.
	pctx, cancel := context.WithTimeout(context.Background(), oidcProviderTimeout)
	defer cancel()

	provider, err := oidc.NewProvider(pctx, oidcCfg.IssuerURL)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	oauth2Config := oauth2.Config{
		ClientID:     oidcCfg.ClientID,
		ClientSecret: oidcCfg.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  oidcCfg.RedirectURL,
		Scopes:       oidcCfg.Scopes,
	}

	// The fingerprint doubles as the OAuth2 state parameter, exactly as v0
	// does: the CLI generates it, passes it here, and later presents it
	// again at GET /auth/token to claim the session AuthCallbackHandler
	// stashes. v0 flags this itself as worth revisiting (a real anti-CSRF
	// state should not double as the caller's own identifier) -- reproduced
	// as-is rather than silently hardened, since the CLI generates and
	// checks this value and changing its shape here is a wire change.
	ctx.Redirect(oauth2Config.AuthCodeURL(string(fp)), http.StatusFound)
}

// AuthCallbackHandler completes an OIDC login: it exchanges the provider's
// authorization code, verifies the returned ID token, and stashes a freshly
// minted sailor session on the user record for GET /auth/token to collect.
//
// UNAUTHENTICATED by design, the same reasoning as AuthOIDCHandler and
// AuthBasicHandler: the caller has no sailor token yet, because this is
// where one is born.
func (c *Core) AuthCallbackHandler(ctx *fasthttp.RequestCtx) {
	state := ctx.QueryArgs().Peek("state")
	if len(state) == 0 {
		c.fail(ctx, http.StatusBadRequest, "unknown caller")
		return
	}

	oidcCfg, present, err := c.oidcSetting()
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	if !present {
		c.fail(ctx, http.StatusNotFound, "oidc sailor settings not present")
		return
	}

	if errMsg := ctx.QueryArgs().Peek("error"); len(errMsg) > 0 {
		c.fail(ctx, http.StatusBadRequest, string(errMsg))
		return
	}

	pctx, cancel := context.WithTimeout(context.Background(), oidcProviderTimeout)
	defer cancel()

	provider, err := oidc.NewProvider(pctx, oidcCfg.IssuerURL)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	oauth2Config := oauth2.Config{
		ClientID:     oidcCfg.ClientID,
		ClientSecret: oidcCfg.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  oidcCfg.RedirectURL,
		Scopes:       oidcCfg.Scopes,
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: oidcCfg.ClientID})

	code := ctx.QueryArgs().Peek("code")
	token, err := oauth2Config.Exchange(pctx, string(code))
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		c.fail(ctx, http.StatusInternalServerError, "missing id_token")
		return
	}

	idToken, err := verifier.Verify(pctx, rawIDToken)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, "token verification failed")
		return
	}

	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		c.fail(ctx, http.StatusInternalServerError, "cannot parse claims from token")
		return
	}

	// email is how a sailor identity is keyed everywhere else in this
	// package (users, RBAC, app tokens) -- an IdP that omits it from the ID
	// token leaves nothing to look up or provision against.
	email, ok := claims["email"].(string)
	if !ok {
		c.log.Error("oidc: scopes must include email, since email is the sailor username for an OIDC login")
		c.fail(ctx, http.StatusInternalServerError, "error while updating sailor user")
		return
	}

	// Sailor's own session policy overrides whatever the IdP granted: its
	// exp is the IdP's choice, this one is ours, and iss/sub/aud identify
	// the token as sailor's own from here on, not the provider's.
	claims["iss"] = issuerSailor
	claims["sub"] = subjectOIDC
	claims["aud"] = issuerSailor
	claims["exp"] = time.Now().Add(HumanTokenValidity).Unix()
	claims["access_key"] = c.settings.AccessKey
	claims["secret_key"] = c.settings.SecretKey

	sctx, scancel := c.storeCtx()
	defer scancel()

	var sailorToken string
	err = c.store.Begin(sctx, func(tx store.Tx) error {
		user, err := tx.GetUser(email)
		switch {
		case err == nil:
			// An existing identity carries its own grants into the new
			// token -- an OIDC login must not silently escalate or reset
			// what an admin already configured for this user.
			claims["roles"] = user.Roles
			claims["permissions"] = user.Permissions
			claims["allowed_apps"] = user.AllowedApps
		case errors.Is(err, store.ErrNotFound):
			// Brand new identity, provisioned with no grants at all --
			// matching v0 exactly: an OIDC login alone never hands out any
			// capability, only an authenticated email.
			user = store.User{Email: email, Username: email}
		default:
			return err
		}

		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims(claims)).
			SignedString([]byte(c.settings.TokenKey))
		if err != nil {
			return err
		}
		sailorToken = signed
		user.Token = signed
		user.Fingerprint = string(state)

		return tx.PutUser(user)
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, "error while updating sailor user")
		return
	}

	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey(sailorTokenCookie)
	cookie.SetValue(sailorToken)
	cookie.SetSecure(true)
	cookie.SetHTTPOnly(true)
	cookie.SetPath("/")
	cookie.SetDomain(string(ctx.Host()))
	cookie.SetMaxAge(int(time.Until(idToken.Expiry).Seconds()))
	cookie.SetSameSite(fasthttp.CookieSameSiteLaxMode)
	ctx.Response.Header.SetCookie(cookie)

	c.ok(ctx)
}

// oidcSetting decodes the instance's "oidc" settings block.
//
// Mirrors rxSettingsFromRaw/consoleHostsFromRaw's technique in
// cmd/sailor-v1/main.go for the same reason: v1 carries this block as
// untyped JSON in store.InstanceSettings.Raw rather than modelling it as its
// own column, the same way GET /setting reproduces every other block
// verbatim. present is false exactly when v0's own `ss.OIDC == nil` check
// would be true -- no block configured at all.
func (c *Core) oidcSetting() (oidcValidation, bool, error) {
	sctx, cancel := c.storeCtx()
	defer cancel()

	var existing store.InstanceSettings
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		v, err := tx.GetSettings()
		if err != nil {
			return err
		}
		existing = v
		return nil
	})
	if err != nil {
		return oidcValidation{}, false, err
	}

	raw, ok := existing.Raw["oidc"]
	if !ok || raw == nil {
		return oidcValidation{}, false, nil
	}

	b, err := json.Marshal(raw)
	if err != nil {
		return oidcValidation{}, false, err
	}
	var v oidcValidation
	if err := json.Unmarshal(b, &v); err != nil {
		return oidcValidation{}, false, err
	}
	return v, true, nil
}
