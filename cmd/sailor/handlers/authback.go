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
package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coreos/go-oidc"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
)

func (sc *SailorCore) AuthCallbackHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	state := ctx.QueryArgs().Peek("state")
	if len(state) == 0 {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{"unknown caller"})
		return
	}

	ss, err := sc.SailorSail.GetSailorSetting()
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	if ss.OIDC == nil {
		ctx.SetStatusCode(http.StatusNotFound)
		enc.Encode(ResponseMessage{Message: "oidc sailor settings not present"})
		return
	}

	oidcConfig := &oidc.Config{
		ClientID: ss.OIDC.ClientID,
	}

	provider, err := oidc.NewProvider(ctx, ss.OIDC.IssuerURL)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	oauth2Config := oauth2.Config{
		ClientID:     ss.OIDC.ClientID,
		ClientSecret: ss.OIDC.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  ss.OIDC.RedirectURL,
		Scopes:       ss.OIDC.Scopes,
	}

	verifier := provider.Verifier(oidcConfig)

	if errMsg := ctx.QueryArgs().Peek("error"); string(errMsg) != "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: string(errMsg)})
		return
	}

	code := ctx.QueryArgs().Peek("code")
	token, err := oauth2Config.Exchange(ctx, string(code))
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	sc.Log.Debug("received token from callback", zap.Any("token", *token))

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "missing id_token"})
		return
	}

	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "token verification failed"})
		return
	}

	// TODO :: we only marshal the things that we need
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "cannot parse claims from token"})
		return
	}

	// TODO :: we need to add security validation that the token issuer is the one
	// which is defined in OIDC Setting, we need to add validation setting in sailor
	// settings

	var sailorToken string
	err = sc.dbconns[BUCKET_ADMIN].Update(func(tx *bolt.Tx) error {
		userBucket := tx.Bucket([]byte(BUCKET_USERS))
		if userBucket == nil {
			// this case should not happen because while creating _admin sail
			// we create user bucket, so it is technically a unrecoverable error
			return errors.New("cannot find users volume to save into")
		}

		var (
			email string
			ok    bool
		)
		if email, ok = claims["email"].(string); !ok {
			sc.Log.Error("oidc:scopes must include email, because email serves of a sailor username for oidc based flows")
			return errors.New("")
		}
		userBytes := userBucket.Get([]byte(email))

		// this user has already been a part of sailor, so we only update
		// the claims for /token call
		var user DBUser
		if userBytes != nil {
			json.Unmarshal(userBytes, &user)
			claims["iss"] = "sailor"
			claims["sub"] = "sailor-oidc"
			claims["aud"] = "sailor"
			// override the IdP's own exp - sailor's session length is its
			// own policy, not whatever the identity provider granted.
			claims["exp"] = time.Now().Add(TOKEN_VALIDITY).Unix()
			claims["roles"] = user.Roles
			claims["permissions"] = user.Permissions
			claims["allowed_apps"] = user.AllowedApps
			claims["access_key"] = sc.setting.AccessKey
			claims["secret_key"] = sc.setting.SecretKey

			var err error
			sailorToken, err = jwtFromClaims(getMapClaims(claims), sc.setting.TokenKey)
			if err != nil {
				return errors.New("error while generating token")
			}
			user.Token = sailorToken
			user.Fingerprint = string(state)
		} else {
			claims["iss"] = "sailor"
			claims["sub"] = "sailor-oidc"
			claims["aud"] = "sailor"
			claims["exp"] = time.Now().Add(TOKEN_VALIDITY).Unix()
			claims["access_key"] = sc.setting.AccessKey
			claims["secret_key"] = sc.setting.SecretKey
			sailorToken, err = jwtFromClaims(getMapClaims(claims), sc.setting.TokenKey)
			if err != nil {
				return errors.New("error while generating token")
			}
			user = DBUser{
				Email:       email,
				Username:    email,
				Token:       sailorToken,
				Fingerprint: string(state),
			}
		}

		userBytes, err = json.Marshal(user)
		if err != nil {
			return err
		}
		return userBucket.Put([]byte(email), userBytes)
	})

	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "error while updating sailor user"})
		return
	}

	// set secure cookie for frontend to take charge
	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)

	cookie.SetKey("__sailor_token")
	cookie.SetValue(sailorToken)
	cookie.SetSecure(true)
	cookie.SetHTTPOnly(true)
	cookie.SetPath("/")
	cookie.SetDomain(string(ctx.Host()))
	cookie.SetMaxAge(int(time.Until(idToken.Expiry)))
	cookie.SetSameSite(fasthttp.CookieSameSiteLaxMode)

	ctx.Response.Header.SetCookie(cookie)

	// TODO :: we will redirect this to the console page
	enc.Encode(ResponseMessage{Message: "ok"})
}
