package handlers

import (
	"encoding/json"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

func (sc *SailorCore) GetProjects(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)
	projects, err := sc.SailorSail.GetProjects()
	if err != nil {
		sc.Log.Error("unable to get projects list from meta bucket", zap.Error(err))
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		enc.Encode(ResponseMessage{"error while getting sailor projects"})
		return
	}

	result := make([]v1.ProjectListItem, len(projects))
	for i, p := range projects {
		result[i] = v1.ProjectListItem{
			Ns:        p.Ns,
			App:       p.App,
			SailorURI: createSailorURI(p.Ns, p.App, sc.setting.AccessKey, sc.setting.SecretKey, sc.setting.HostURL),
		}
	}
	enc.Encode(result)
}

func (sc *SailorCore) GetResourceList(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)
	var (
		projectKey string
	)
	if key, ok := ctx.UserValue("projectKey").(string); ok {
		projectKey = key
	}
	resources, err := sc.SailorSail.GetResourceKeys(projectKey)
	if err != nil {
		sc.Log.Error("unable to get resource list from meta bucket", zap.Error(err))
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		enc.Encode(ResponseMessage{"error while getting sailor resources"})
		return
	}

	enc.Encode(resources)
}
