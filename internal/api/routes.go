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
	"github.com/fasthttp/router"
	"github.com/valyala/fasthttp"
)

// Role and permission names.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"

	PermSuperAdmin       = "super:*"
	PermCreateProject    = "create_proj"
	PermCreateResource   = "create_res"
	PermCreateDeployment = "create_dep"
	PermViewDeploy       = "view_deploy"
	PermDeploy           = "deploy"
	PermViewSetting      = "view_setting"
	PermEditSetting      = "edit_setting"
	PermViewGatekeeper   = "view_gatekeeper"
	PermEditGatekeeper   = "edit_gatekeeper"
	PermEditSignal       = "edit_signal"
	PermCreateEncrypted  = "create_encrypted"
	PermDeployEncrypted  = "deploy_encrypted"
	PermViewEncrypted    = "view_encrypted"
)

// RegisterRoutes wires the v1 handlers onto a router group.
//
// Paths and RBAC constraints mirror v0 exactly. Three distinct ns/app URL
// shapes coexist in this API and are NOT interchangeable:
//
//	/api/v1/resource/{namespace}/{app}/{name}   two segments
//	/api/v1/project/{namespace}/{app}/...       two segments
//	/api/v1/project/{projectKey}/resources      one combined segment
func (c *Core) RegisterRoutes(g *router.Group) {
	g.PUT("/resource/{namespace}/{app}/{name}",
		c.Authenticated(c.CreateResourceHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermCreateResource},
		}))

	g.GET("/resource/{namespace}/{app}/{name}", c.ClientCallable(c.GetResourceHandler))

	// Consumer self-reporting: an app token's permissions claim is always
	// empty (see mintAppToken), so this -- like GetResourceHandler above --
	// must require no Permissions at all, only the Roles/allowed_apps check
	// every app token already satisfies for its own project.
	g.POST("/resource/{namespace}/{app}/{name}/consumer-report",
		c.Authenticated(c.ReportConsumerHandler, RBACConstraints{
			Roles: []string{RoleUser},
		}))

	g.GET("/resource/{namespace}/{app}/{name}/consumers",
		c.Authenticated(c.ListConsumersHandler, RBACConstraints{
			Roles: []string{RoleAdmin, RoleUser},
		}))

	g.PUT("/resource/{namespace}/{app}/{name}/deployment",
		c.Authenticated(c.CreateDeploymentHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermCreateDeployment},
		}))

	g.POST("/resource/{namespace}/{app}/{name}/deploy",
		c.Authenticated(c.DeployResourceHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermDeploy},
		}))

	g.GET("/resource/{namespace}/{app}/{name}/deployment",
		c.Authenticated(c.GetDeploymentHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermViewDeploy},
		}))

	// Same trust level as the list above: viewing one version's content is
	// not a deeper capability than viewing that version exists at all.
	g.GET("/resource/{namespace}/{app}/{name}/deployment/{version}/content",
		c.Authenticated(c.GetDeploymentContentHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermViewDeploy},
		}))

	g.GET("/resource/{namespace}/{app}/{name}/gatekeeper",
		c.Authenticated(c.GetGatekeeperScriptHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermViewGatekeeper},
		}))

	g.POST("/resource/{namespace}/{app}/{name}/gatekeeper",
		c.Authenticated(c.UpdateGatekeeperScriptHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermEditGatekeeper},
		}))

	g.POST("/resource/{namespace}/{app}/{name}/gatekeeper/test",
		c.Authenticated(c.TestGatekeeperScriptHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermEditGatekeeper},
		}))

	// Unauthenticated by design: the CLI's version gate calls this before it
	// has a token, including before `sailor login`.
	g.GET("/setting/manifest", c.GetManifestHandler)

	g.GET("/setting",
		c.Authenticated(c.GetSettingsHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.POST("/setting",
		c.Authenticated(c.UpdateSettingsHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.POST("/setting/manifest",
		c.Authenticated(c.UpdateManifestHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.GET("/setting/plug",
		c.Authenticated(c.GetPlugsHandler, RBACConstraints{
			Roles:       []string{RoleAdmin, RoleUser},
			Permissions: []string{PermEditSignal},
		}))

	g.GET("/auth/rbac",
		c.Authenticated(c.GetRBACHandler, RBACConstraints{
			Roles: []string{RoleAdmin, RoleUser},
		}))

	g.POST("/auth/rbac",
		c.Authenticated(c.UpdateRBACHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.PUT("/auth/user",
		c.Authenticated(c.CreateUserHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.GET("/auth/user/{user}",
		c.Authenticated(c.GetUserHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.GET("/audit",
		c.Authenticated(c.GetAuditHandler, RBACConstraints{
			Roles: []string{RoleAdmin},
		}))

	g.PUT("/project/{namespace}/{app}",
		c.Authenticated(c.CreateProjectHandler, RBACConstraints{
			Roles:       []string{RoleAdmin, RoleUser},
			Permissions: []string{PermSuperAdmin, PermCreateProject},
		}))

	g.GET("/projects",
		c.Authenticated(c.GetProjectsHandler, RBACConstraints{
			Roles: []string{RoleAdmin, RoleUser},
		}))

	g.GET("/project/{projectKey}/resources",
		c.Authenticated(c.GetResourceListHandler, RBACConstraints{
			Roles: []string{RoleAdmin, RoleUser},
		}))

	// App tokens are admin-only to mint and revoke, matching v0.
	g.PUT("/project/{namespace}/{app}/token",
		c.Authenticated(c.CreateAppTokenHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.GET("/project/{namespace}/{app}/token",
		c.Authenticated(c.ListAppTokensHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.DELETE("/project/{namespace}/{app}/token/{id}",
		c.Authenticated(c.RevokeAppTokenHandler, RBACConstraints{
			Roles:       []string{RoleAdmin},
			Permissions: []string{PermSuperAdmin},
		}))

	g.GET("/resource/{namespace}/{app}/{name}/gatekeeper/history",
		c.Authenticated(c.GetGatekeeperScriptHistoryHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermViewGatekeeper},
		}))

	g.POST("/resource/{namespace}/{app}/{name}/setting",
		c.Authenticated(c.UpdateResourceSettingHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermEditSetting},
		}))

	g.GET("/resource/{namespace}/{app}/{name}/setting",
		c.Authenticated(c.GetResourceSettingHandler, RBACConstraints{
			Roles:       []string{RoleUser},
			Permissions: []string{PermViewSetting},
		}))

	// UNAUTHENTICATED by design: these are the entry points that exchange
	// credentials or complete an OIDC round trip to mint an opaque session token.
	g.POST("/auth/basic", c.AuthBasicHandler)
	g.GET("/auth/oidc", c.AuthOIDCHandler)
	g.ANY("/auth/callback", c.AuthCallbackHandler)

	// Self-service password change (requires x-old-pass and target == caller)
	// or admin password reset (requires super:*); enforced inside the handler.
	g.POST("/setting/passwd",
		c.Authenticated(c.ChangePasswordHandler, RBACConstraints{
			Roles: []string{RoleAdmin, RoleUser},
		}))
}

// ClientCallable gates a project-scoped route that both app tokens and human
// callers reach. Authentication is always enforced before any store lookup so
// nonexistent projects cannot be enumerated unauthenticated.
func (c *Core) ClientCallable(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		p := extractParams(ctx)
		if p.ProjectKey == "" {
			c.fail(ctx, fasthttp.StatusForbidden, "unable to identify sailor project")
			return
		}
		c.Authenticated(next, RBACConstraints{Roles: []string{RoleUser}})(ctx)
	}
}
