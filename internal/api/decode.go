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
	"encoding/json"
	"strings"

	"github.com/BurntSushi/toml"
	"sigs.k8s.io/yaml"
)

// decoders maps a resource's Lang to the function that turns its content into
// a structured map.
//
// sigs.k8s.io/yaml rather than gopkg.in/yaml.v3 is deliberate: it round-trips
// YAML through JSON internally, which guarantees map[string]any with string
// keys. Decoding straight into interface{} with yaml.v3 yields
// map[interface{}]interface{} for nested maps, which is neither valid
// Gatekeeper input nor JSON-marshalable.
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

func init() { decoders["yml"] = decoders["yaml"] }

// normalizeLang lowercases and trims lang, defaulting an empty value to
// "json".
//
// Empty means json, not "unknown format": every resource was implicitly JSON
// before Lang existed, so treating an absent value as opaque would silently
// stop validating every resource that predates the field.
func normalizeLang(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if lang == "" {
		lang = "json"
	}
	return lang
}

// validateStructuredContent enforces that content parses as its declared
// Lang.
//
// Applied whether or not a Gatekeeper script is attached — a resource that
// declares json must contain json. A lang with no registered decoder (free
// text, or anything else opaque) has nothing to enforce and always passes.
func validateStructuredContent(lang string, raw []byte) error {
	decode, ok := decoders[normalizeLang(lang)]
	if !ok {
		return nil
	}
	_, err := decode(raw)
	return err
}

// decodeForGatekeeper returns the best structured shape available for lang:
// the decoder's output when there is one and it parses, or
// {"content": "<raw>"} otherwise.
//
// This keeps `rs` an object in a Gatekeeper script regardless of format, so
// string-oriented rules still work against rs.content for an opaque resource.
// Unlike validateStructuredContent it falls back silently, because its job is
// to hand the script a usable shape rather than to reject anything.
func decodeForGatekeeper(lang string, raw []byte) map[string]any {
	if decode, ok := decoders[normalizeLang(lang)]; ok {
		if m, err := decode(raw); err == nil && m != nil {
			return m
		}
	}
	return map[string]any{"content": string(raw)}
}
