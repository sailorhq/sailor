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

// Package contract holds strings that are part of Sailor's public wire
// contract.
//
// These are not log lines or developer-facing diagnostics. The CLI prints
// them verbatim to a terminal and the console renders them in a toast, so
// their exact wording is as much a part of the API as the status code they
// arrive with. They live in one package, consumed by production code AND by
// tests, so a well-meaning rewording cannot drift from what the conformance
// vectors recorded.
//
// Changing any string here is a breaking change and needs an entry in
// conformance/BREAKS.md.
package contract

// Deployment and activation messages.
const (
	// MsgRollbackNoOpFmt is returned with HTTP 409 when a rollback is
	// requested to the version the active release already rolled back to.
	// Formatted with the target version as a STRING, matching v0.
	MsgRollbackNoOpFmt = "current version is already a rollback to version %s, nothing deployed"

	// MsgNoDeploymentWithVersionFmt accompanies HTTP 400 when activating a
	// version that does not exist.
	MsgNoDeploymentWithVersionFmt = "no deployment with version: %s"

	// MsgResourceNeverDeployed accompanies HTTP 404 from GET /resource when
	// the resource exists but has never been activated.
	MsgResourceNeverDeployed = "this resource was never deployed!"

	// MsgVersionRequired and MsgVersionNotANumber are the two pre-flight
	// rejections on the activate endpoint.
	MsgVersionRequired   = "version is required"
	MsgVersionNotANumber = "version is not a number"

	// MsgDescriptionRequired and MsgEmptyData are the pre-flight rejections
	// on deployment create.
	MsgDescriptionRequired = "description is required to create a deployment"
	MsgEmptyData           = "cannot create deployment with empty data"

	// MsgEmptyParams is returned when ns, app or resource name is missing.
	MsgEmptyParams = "namespace, app, or resource name should not be empty"

	// MsgCreateDeploymentFailed is the GENERIC failure body on deployment
	// create.
	//
	// It is deliberately uninformative, and that is preserved on purpose.
	// v0's stale-local_version check returns a plain fmt.Errorf rather than a
	// *ValidationError, so it misses the 400 branch and lands here as a 500 —
	// discarding the genuinely useful "local version is not up to date,
	// current version is N" and telling the user to contact an admin about
	// an ordinary optimistic-concurrency conflict they could have retried.
	//
	// Recorded as lifecycle.create.staleversion.conflict and kept by explicit
	// decision: backwards compatibility outranks the improvement here.
	MsgCreateDeploymentFailed = "unable to create a deployment at the moment, contact your sailor admin."
)

// Authentication and authorization messages.
const (
	MsgUnableToAuthenticate = "unable to authenticate"
	MsgInvalidToken         = "invalid token"
	MsgInsufficientAccess   = "insufficient access"
	MsgInsufficientPerms    = "insufficient permissions"

	// MsgTokenNotValid is returned when a token parses but fails validation,
	// typically because it has expired.
	MsgTokenNotValid = "provided sailor token is not valid"

	// MsgInvalidTokenIssuer and MsgInvalidTokenAccessKey are v0's deliberately
	// opaque rejections for a token that is cryptographically fine but was
	// not issued by THIS instance. The "#1"/"#2" suffixes let an operator
	// find the branch in the logs without telling an attacker which check
	// failed.
	MsgInvalidTokenIssuer    = "invalid token #1"
	MsgInvalidTokenAccessKey = "invalid token #2"

	// MsgAppTokenRevoked is returned when a project-scoped app token has been
	// revoked or is unknown.
	MsgAppTokenRevoked = "app token revoked or unknown"
)
