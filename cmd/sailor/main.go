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
package main

import (
	"os"
	"strings"
	"sync"

	"github.com/sailorhq/sailor/cmd/sailor/handlers"
	"github.com/sailorhq/sailor/cmd/sailor/routes"
	"go.uber.org/zap"

	"github.com/fasthttp/router"
	"github.com/valyala/fasthttp"
)

// var staticConsoleFS embed.FS

var Version string

func main() {
	core := handlers.NewSailorCore(Version)

	if core == nil {
		panic("core of sailor was unable to start! check for errors...")
	}

	core.Log.Info("sailor core initialized")

	r := router.New()
	apiV1 := r.Group("/api/v1")

	core.Log.Info("initializing core routes")

	// Register all route groups
	routes.RegisterSettingRoutes(apiV1, core)
	routes.RegisterAuthRoutes(apiV1, core)
	routes.RegisterProjectRoutes(apiV1, core)
	routes.RegisterResourceRoutes(apiV1, core)
	routes.RegisterAuditRoutes(apiV1, core)

	hooksK8s := r.Group("/hooks/k8s")
	routes.RegisterK8sHookRoutes(hooksK8s, core)

	// it is best to take SAILOR_PORT through ENV because people have their own
	// deployment flow
	port := os.Getenv("SAILOR_PORT")
	if port == "" {
		port = ":7766"
	}
	core.Log.Info("[🐧] sailor core: ", zap.String("version", Version))
	core.Log.Info("[🐧] starting core sailor server", zap.String("port", port))

	var coreHandler fasthttp.RequestHandler = r.Handler
	consoleHosts := core.GetConsoleHosts()
	if len(consoleHosts) > 0 {
		// we need to add CORS for console hosts
		core.Log.Info("enabling CORS for console hosts", zap.Strings("hosts", consoleHosts))
		coreHandler = core.WithCors(r.Handler)
	}

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()

		// Use ListenAndServe for non-TLS (HTTP)
		if err := fasthttp.ListenAndServe(port, coreHandler); err != nil {
			core.Log.Error("unable to start sailor core [http]", zap.Error(err))
		}
	}()

	// Start HTTPS listener only when SAILOR_SECURE is enabled and both
	// TLS cert and key paths are explicitly provided via environment variables.
	secureFlag := os.Getenv("SAILOR_SECURE")
	tlsCert := os.Getenv("SAILOR_TLS_CERT")
	tlsKey := os.Getenv("SAILOR_TLS_KEY")
	if strings.EqualFold(secureFlag, "true") || secureFlag == "1" {
		if tlsCert != "" && tlsKey != "" {
			tlsPort := os.Getenv("SAILOR_TLS_PORT")
			if tlsPort == "" {
				tlsPort = ":443"
			}
			wg.Add(1)
			go func() {
				defer wg.Done()

				core.Log.Info("[🐧] starting core secure server", zap.String("port", tlsPort))

				if err := fasthttp.ListenAndServeTLS(tlsPort, tlsCert, tlsKey, coreHandler); err != nil {
					core.Log.Error("unable to start sailor core [https]", zap.Error(err))
				}
			}()
		} else {
			core.Log.Warn("SAILOR_SECURE is enabled but SAILOR_TLS_CERT or SAILOR_TLS_KEY is missing; skipping HTTPS listener")
		}
	}

	// Wait forever
	wg.Wait()
}
