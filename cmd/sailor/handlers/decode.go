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
	"strings"

	"github.com/BurntSushi/toml"
	"sigs.k8s.io/yaml"
)

// decoders maps a resource's Lang setting to the function that turns its raw
// content into a structured map for Gatekeeper. sigs.k8s.io/yaml (not
// gopkg.in/yaml.v3) is used deliberately: it round-trips YAML through JSON
// internally, which is what guarantees map[string]any with string keys -
// yaml.v3 decoded straight into interface{} would produce
// map[interface{}]interface{} for nested maps, which isn't valid Gatekeeper
// input and isn't JSON-marshalable either.
var decoders = map[string]func([]byte) (map[string]any, error){
	"json": func(b []byte) (map[string]any, error) {
		var m map[string]any
		err := json.Unmarshal(b, &m)
		return m, err
	},
	"yaml": func(b []byte) (map[string]any, error) {
		var m map[string]any
		err := yaml.Unmarshal(b, &m)
		return m, err
	},
	"toml": func(b []byte) (map[string]any, error) {
		var m map[string]any
		err := toml.Unmarshal(b, &m)
		return m, err
	},
}

func init() {
	decoders["yml"] = decoders["yaml"]
}

// decodeForGatekeeper returns the best structured shape available for lang -
// the registered decoder's output when lang has one and it parses
// successfully, or {"content": string(raw)} otherwise. This keeps `rs`
// always an object in a Gatekeeper script regardless of the resource's
// language, so string-oriented rules (contains, startsWith, ...) still work
// against rs.content even when there's no structured decoder for the format.
//
// An empty lang defaults to "json", not the raw-content fallback: every
// resource was implicitly JSON before Lang existed (and CreateResourceHandler
// defaults new resources to it too), so treating "no lang set" as "unknown
// format" would silently break Gatekeeper for any resource that predates
// this or was created without an explicit Setting.
func decodeForGatekeeper(lang string, raw []byte) map[string]any {
	lang = normalizeLang(lang)
	if decode, ok := decoders[lang]; ok {
		if m, err := decode(raw); err == nil && m != nil {
			return m
		}
	}
	return map[string]any{"content": string(raw)}
}

// normalizeLang lowercases/trims lang and defaults an empty value to "json" -
// every resource was implicitly JSON before Lang existed, and
// CreateResourceHandler defaults new resources to it too.
func normalizeLang(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if lang == "" {
		lang = "json"
	}
	return lang
}

// validateStructuredContent enforces that content actually conforms to a
// resource's declared Lang, for langs that have a registered decoder
// (json/yaml/toml) - unlike decodeForGatekeeper, this does NOT fall back
// silently on failure, since its purpose is to reject malformed content, not
// to hand Gatekeeper a best-effort shape. A lang with no registered decoder
// (a free-text format, or any other opaque string) has nothing to enforce
// against and always passes.
func validateStructuredContent(lang string, raw []byte) error {
	decode, ok := decoders[normalizeLang(lang)]
	if !ok {
		return nil
	}
	_, err := decode(raw)
	return err
}
