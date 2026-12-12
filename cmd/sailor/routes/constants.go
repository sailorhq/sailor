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
package routes

// Role constants
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Permission constants
const (
	PermissionSuperAdmin       = "super:*"
	PermissionCreateProject    = "create_proj"
	PermissionCreateResource   = "create_res"
	PermissionCreateDeployment = "create_dep"
	PermissionsViewDeploy      = "view_deploy"
	PermissionDeploy           = "deploy"
	PermissionViewSetting      = "view_setting"
	PermissionEditSetting      = "edit_setting"
	PermissionViewGatekeeper   = "view_gatekeeper"
	PermissionEditGatekeeper   = "edit_gatekeeper"
	PermissionEditSignal       = "edit_signal"
	// PermissionCreateEncrypted/PermissionDeployEncrypted are checked
	// in-handler (not via route-level RBACConstraints, since whether a
	// request targets an encrypted resource isn't known until the request
	// body/stored resource is read) in addition to
	// PermissionCreateResource/PermissionCreateDeployment - required only
	// when the target resource is, or is being created as, Encrypted.
	PermissionCreateEncrypted = "create_encrypted"
	PermissionDeployEncrypted = "deploy_encrypted"
)
