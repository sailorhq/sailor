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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	oidc "github.com/coreos/go-oidc"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	"golang.org/x/oauth2"
)

const (
	// sailorTokenCookie is the HttpOnly session cookie set by AuthCallbackHandler
	// for browser console logins.
	sailorTokenCookie = "__sailor_token"

	// oidcStateCookie carries the HMAC-signed anti-CSRF state, PKCE verifier,
	// and optional CLI loopback callback parameters across the OIDC redirect.
	oidcStateCookie = "__sailor_oidc_state"

	oidcStateTTL   = 5 * time.Minute
	oidcStateScope = "oidc-state-hmac"

	// oidcProviderTimeout bounds calls out to the identity provider.
	oidcProviderTimeout = 15 * time.Second
)

type oidcStatePayload struct {
	State        string `json:"s"`
	CodeVerifier string `json:"v"`
	CLIPort      int    `json:"p,omitempty"`
	CLIState     string `json:"cs,omitempty"`
	Exp          int64  `json:"e"`
}

func (c *Core) signOIDCState(p oidcStatePayload) (string, error) {
	key, err := vault.DeriveSubkey(c.settings.MasterKey, oidcStateScope)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(raw)
	sig := mac.Sum(nil)

	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (c *Core) verifyOIDCState(cookieVal string) (oidcStatePayload, error) {
	parts := strings.Split(cookieVal, ".")
	if len(parts) != 2 {
		return oidcStatePayload{}, errors.New("malformed oidc state cookie")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return oidcStatePayload{}, errors.New("malformed oidc state payload")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return oidcStatePayload{}, errors.New("malformed oidc state signature")
	}

	key, err := vault.DeriveSubkey(c.settings.MasterKey, oidcStateScope)
	if err != nil {
		return oidcStatePayload{}, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(raw)
	expected := mac.Sum(nil)
	if !hmac.Equal(sig, expected) {
		return oidcStatePayload{}, errors.New("invalid oidc state signature")
	}

	var p oidcStatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return oidcStatePayload{}, errors.New("corrupt oidc state payload")
	}
	if time.Now().Unix() > p.Exp {
		return oidcStatePayload{}, errors.New("expired oidc state")
	}
	return p, nil
}

func randomURLSafe(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// AuthOIDCHandler starts an OIDC Authorization Code + PKCE (S256) flow with a
// server-generated anti-CSRF state bound to an HttpOnly HMAC-signed cookie.
//
// CLI callers may pass ?cli_port=<1024..65535>&cli_state=<random> so the
// callback redirects directly to their local loopback listener instead of
// stashing tokens on the user record.
func (c *Core) AuthOIDCHandler(ctx *fasthttp.RequestCtx) {
	var (
		cliPort  int
		cliState string
	)
	if rawPort := strings.TrimSpace(string(ctx.QueryArgs().Peek("cli_port"))); rawPort != "" {
		port, err := strconv.Atoi(rawPort)
		if err != nil || port < 1024 || port > 65535 {
			c.fail(ctx, http.StatusBadRequest, "invalid cli_port")
			return
		}
		cliState = strings.TrimSpace(string(ctx.QueryArgs().Peek("cli_state")))
		if cliState == "" || len(cliState) > 256 {
			c.fail(ctx, http.StatusBadRequest, "invalid cli_state")
			return
		}
		cliPort = port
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

	pctx, cancel := context.WithTimeout(context.Background(), oidcProviderTimeout)
	defer cancel()

	provider, err := oidc.NewProvider(pctx, oidcCfg.IssuerURL)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	state, err := randomURLSafe(32)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, "failed to generate oidc state")
		return
	}
	codeVerifier := oauth2.GenerateVerifier()

	signedState, err := c.signOIDCState(oidcStatePayload{
		State:        state,
		CodeVerifier: codeVerifier,
		CLIPort:      cliPort,
		CLIState:     cliState,
		Exp:          time.Now().Add(oidcStateTTL).Unix(),
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, "failed to sign oidc state")
		return
	}

	secureCookie := ctx.IsTLS() || strings.HasPrefix(strings.ToLower(oidcCfg.RedirectURL), "https://")

	stateCookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(stateCookie)
	stateCookie.SetKey(oidcStateCookie)
	stateCookie.SetValue(signedState)
	stateCookie.SetHTTPOnly(true)
	stateCookie.SetSecure(secureCookie)
	stateCookie.SetPath("/api/v1/auth/callback")
	stateCookie.SetMaxAge(int(oidcStateTTL.Seconds()))
	stateCookie.SetSameSite(fasthttp.CookieSameSiteLaxMode)
	ctx.Response.Header.SetCookie(stateCookie)

	oauth2Config := oauth2.Config{
		ClientID:     oidcCfg.ClientID,
		ClientSecret: oidcCfg.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  oidcCfg.RedirectURL,
		Scopes:       oidcCfg.Scopes,
	}

	ctx.Redirect(oauth2Config.AuthCodeURL(state, oauth2.S256ChallengeOption(codeVerifier)), http.StatusFound)
}

// AuthCallbackHandler completes an OIDC login: it verifies the HMAC-signed
// state cookie against the query state (anti-CSRF), exchanges the authorization
// code using the bound PKCE verifier, verifies the ID token and email, mints an
// opaque user session token in auth_token, and either redirects to the CLI's
// localhost callback or sets the HttpOnly __sailor_token browser cookie.
func (c *Core) AuthCallbackHandler(ctx *fasthttp.RequestCtx) {
	if errMsg := ctx.QueryArgs().Peek("error"); len(errMsg) > 0 {
		c.fail(ctx, http.StatusBadRequest, string(errMsg))
		return
	}

	state := string(ctx.QueryArgs().Peek("state"))
	if state == "" {
		c.fail(ctx, http.StatusBadRequest, "missing state")
		return
	}

	// Expire the state cookie immediately so it cannot be replayed.
	clearCookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(clearCookie)
	clearCookie.SetKey(oidcStateCookie)
	clearCookie.SetValue("")
	clearCookie.SetHTTPOnly(true)
	clearCookie.SetPath("/api/v1/auth/callback")
	clearCookie.SetMaxAge(-1)
	ctx.Response.Header.SetCookie(clearCookie)

	rawStateCookie := string(ctx.Request.Header.Cookie(oidcStateCookie))
	if rawStateCookie == "" {
		c.fail(ctx, http.StatusForbidden, "invalid or expired oidc state")
		return
	}

	statePayload, err := c.verifyOIDCState(rawStateCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(state), []byte(statePayload.State)) != 1 {
		c.fail(ctx, http.StatusForbidden, "invalid or expired oidc state")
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

	code := string(ctx.QueryArgs().Peek("code"))
	token, err := oauth2Config.Exchange(pctx, code, oauth2.VerifierOption(statePayload.CodeVerifier))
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

	email, ok := claims["email"].(string)
	if !ok || strings.TrimSpace(email) == "" {
		c.log.Error("oidc: scopes must include email, since email is the sailor username for an OIDC login")
		c.fail(ctx, http.StatusInternalServerError, "error while updating sailor user")
		return
	}

	if verified, present := claims["email_verified"].(bool); present && !verified {
		c.fail(ctx, http.StatusForbidden, "email is not verified")
		return
	}

	sctx, scancel := c.storeCtx()
	defer scancel()

	var (
		sailorToken string
		expiresAt   time.Time
	)
	err = c.store.Begin(sctx, func(tx store.Tx) error {
		_, err := tx.GetUser(email)
		switch {
		case err == nil:
			// Preserve existing user record and grants untouched.
		case errors.Is(err, store.ErrNotFound):
			// Provision bare identity with zero grants.
			if err := tx.PutUser(store.User{Email: email, Username: email}); err != nil {
				return err
			}
		default:
			return err
		}

		tokID, err := generateID("usrtok", 24)
		if err != nil {
			return err
		}
		raw, hash, err := GenerateOpaqueToken(TokenPrefixUser)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		expires := now.Add(HumanTokenValidity)

		if err := tx.PutAuthToken(store.AuthToken{
			ID:        tokID,
			TokenHash: hash,
			Kind:      store.AuthTokenUser,
			UserEmail: email,
			CreatedAt: now,
			ExpiresAt: expires,
		}); err != nil {
			return err
		}

		sailorToken = raw
		expiresAt = expires
		return nil
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, "error while updating sailor user")
		return
	}

	if statePayload.CLIPort > 0 {
		target := fmt.Sprintf("http://127.0.0.1:%d/callback?token=%s&state=%s&expires_at=%s",
			statePayload.CLIPort,
			url.QueryEscape(sailorToken),
			url.QueryEscape(statePayload.CLIState),
			url.QueryEscape(expiresAt.Format(time.RFC3339)),
		)
		ctx.Redirect(target, http.StatusFound)
		return
	}

	secureCookie := ctx.IsTLS() || strings.HasPrefix(strings.ToLower(oidcCfg.RedirectURL), "https://")

	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey(sailorTokenCookie)
	cookie.SetValue(sailorToken)
	cookie.SetSecure(secureCookie)
	cookie.SetHTTPOnly(true)
	cookie.SetPath("/")
	if host := string(ctx.Host()); host != "" {
		cookie.SetDomain(host)
	}
	cookie.SetMaxAge(int(HumanTokenValidity.Seconds()))
	cookie.SetSameSite(fasthttp.CookieSameSiteLaxMode)
	ctx.Response.Header.SetCookie(cookie)

	c.ok(ctx)
}

// oidcSetting decodes the instance's "oidc" settings block and unseals its
// client_secret when stored as a scoped envelope.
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
	if vault.IsScopedEnvelope([]byte(v.ClientSecret)) {
		plain, err := vault.OpenScoped(c.settings.MasterKey, settingsOIDCScope, []byte(v.ClientSecret))
		if err != nil {
			return oidcValidation{}, false, fmt.Errorf("decrypting oidc client_secret: %w", err)
		}
		v.ClientSecret = string(plain)
	}
	return v, true, nil
}
