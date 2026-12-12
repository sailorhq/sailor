package handlers

import (
	"encoding/json"
	"fmt"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
)

// GetKeyPairHandler returns the sailor instance's KEK-derivation material
// directly from server-side settings for any caller that already passed
// ClientCallable (human token or non-revoked app token) - it used to
// require the caller's own JWT to already carry access_key/secret_key
// claims and just echoed them back, which is both circular (you needed
// them to get them) and unusable by app tokens, which deliberately don't
// carry those claims (see CreateAppTokenHandler).
func (sc *SailorCore) GetKeyPairHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)
	enc.SetEscapeHTML(false)

	params := extractSailorParams(ctx)

	if params.Ns == "" || params.App == "" {
		ctx.SetStatusCode(fasthttp.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace or app should not be empty"})
		return
	}

	projectKey := fmt.Sprintf("%s_%s", params.Ns, params.App)
	if _, ok := sc.dbconns[projectKey]; !ok {
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "no such project in sailor"})
		return
	}

	enc.Encode(v1.KeyPair{
		AccessKey: sc.setting.AccessKey,
		SecretKey: sc.setting.SecretKey,
	})
}
