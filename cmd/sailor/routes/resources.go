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

import (
	"github.com/fasthttp/router"
	"github.com/sailorhq/sailor/cmd/sailor/handlers"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
)

// RegisterResourceRoutes registers all resource-related routes. Resource
// kind (config/secret/misc) no longer exists - every resource is addressed
// by name alone. Existing "config"/"secret" resources are unaffected since
// their storage key already was the literal string "config"/"secret".
func RegisterResourceRoutes(apiV1 *router.Group, core *handlers.SailorCore) {
	// Create resource
	createResourceHandler := core.Authenticated(core.CreateResourceHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionCreateResource},
	})
	apiV1.PUT("/resource/{namespace}/{app}/{name}", createResourceHandler)

	// Get resource
	apiV1.GET("/resource/{namespace}/{app}/{name}", core.ClientCallable(core.GetResourceHandler))

	// Create deployment
	createDeploymentHandler := core.Authenticated(core.CreateDeploymentHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionCreateDeployment},
	})
	apiV1.PUT("/resource/{namespace}/{app}/{name}/deployment", createDeploymentHandler)

	// Get deployment
	getDeploymentHandler := core.Authenticated(core.GetDeploymentHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionsViewDeploy},
	})
	apiV1.GET("/resource/{namespace}/{app}/{name}/deployment", getDeploymentHandler)

	// Deploy resource
	deployResourceHandler := core.Authenticated(core.DeployResourceHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionDeploy},
	})
	apiV1.POST("/resource/{namespace}/{app}/{name}/deploy", deployResourceHandler)

	// Update resource setting
	updateResourceSetting := core.Authenticated(core.UpdateResourceSetting, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionEditSetting},
	})
	apiV1.POST("/resource/{namespace}/{app}/{name}/setting", updateResourceSetting)

	// Get resource setting
	getResourceSetting := core.Authenticated(core.GetResourceSetting, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionViewSetting},
	})
	apiV1.GET("/resource/{namespace}/{app}/{name}/setting", getResourceSetting)

	// Update resource gatekeeper script
	updateResourceGatekeeperScriptHandler := core.Authenticated(core.UpdateResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionEditGatekeeper},
	})
	apiV1.POST("/resource/{namespace}/{app}/{name}/gatekeeper", updateResourceGatekeeperScriptHandler)

	// Get resource gatekeeper script
	getResourceGatekeeperScriptHandler := core.Authenticated(core.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionViewGatekeeper},
	})
	apiV1.GET("/resource/{namespace}/{app}/{name}/gatekeeper", getResourceGatekeeperScriptHandler)

	// Test a gatekeeper script against sample data without saving it
	testResourceGatekeeperScriptHandler := core.Authenticated(core.TestResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionEditGatekeeper},
	})
	apiV1.POST("/resource/{namespace}/{app}/{name}/gatekeeper/test", testResourceGatekeeperScriptHandler)

	// List a resource's past gatekeeper scripts
	getResourceGatekeeperScriptHistoryHandler := core.Authenticated(core.GetResourceGatekeeperScriptHistoryHandler, v1.RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermissionViewGatekeeper},
	})
	apiV1.GET("/resource/{namespace}/{app}/{name}/gatekeeper/history", getResourceGatekeeperScriptHistoryHandler)
}
