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
	"reflect"
	"testing"
)

func TestDecodeForGatekeeper_JSON(t *testing.T) {
	m := decodeForGatekeeper("json", []byte(`{"replicas": 3, "nested": {"enabled": true}}`))
	if m["replicas"] != float64(3) {
		t.Errorf("expected replicas=3, got %v", m["replicas"])
	}
	nested, ok := m["nested"].(map[string]any)
	if !ok || nested["enabled"] != true {
		t.Errorf("expected nested.enabled=true, got %v", m["nested"])
	}
}

func TestDecodeForGatekeeper_YAML(t *testing.T) {
	m := decodeForGatekeeper("yaml", []byte("replicas: 3\nnested:\n  enabled: true\n"))
	if m["replicas"] != float64(3) {
		t.Errorf("expected replicas=3, got %v", m["replicas"])
	}
	nested, ok := m["nested"].(map[string]any)
	if !ok || nested["enabled"] != true {
		t.Errorf("expected nested.enabled=true (as a plain map[string]any, not map[interface{}]interface{}), got %#v", m["nested"])
	}
}

func TestDecodeForGatekeeper_YAMLAliasYml(t *testing.T) {
	m := decodeForGatekeeper("yml", []byte("replicas: 3\n"))
	if m["replicas"] != float64(3) {
		t.Errorf("expected the yml alias to decode like yaml, got %v", m)
	}
}

func TestDecodeForGatekeeper_TOML(t *testing.T) {
	m := decodeForGatekeeper("toml", []byte("replicas = 3\n[nested]\nenabled = true\n"))
	if m["replicas"] != int64(3) {
		t.Errorf("expected replicas=3, got %v (%T)", m["replicas"], m["replicas"])
	}
	nested, ok := m["nested"].(map[string]any)
	if !ok || nested["enabled"] != true {
		t.Errorf("expected nested.enabled=true, got %v", m["nested"])
	}
}

func TestDecodeForGatekeeper_UnknownLangFallsBackToRawContent(t *testing.T) {
	m := decodeForGatekeeper("text", []byte("hello world"))
	want := map[string]any{"content": "hello world"}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("expected %v, got %v", want, m)
	}
}

func TestDecodeForGatekeeper_EmptyLangDefaultsToJSON(t *testing.T) {
	// every resource was implicitly JSON before Lang existed - an empty lang
	// must still decode structurally, not just wrap the raw string.
	m := decodeForGatekeeper("", []byte(`{"replicas": 3}`))
	if m["replicas"] != float64(3) {
		t.Errorf("expected empty lang to decode as JSON, got %v", m)
	}
}

func TestDecodeForGatekeeper_EmptyLangNonJSONContentFallsBackToRawContent(t *testing.T) {
	m := decodeForGatekeeper("", []byte("hello world"))
	if m["content"] != "hello world" {
		t.Errorf("expected content fallback for empty lang with non-JSON content, got %v", m)
	}
}

func TestDecodeForGatekeeper_MalformedStructuredContentFallsBackToRawContent(t *testing.T) {
	// invalid JSON must not error out of Gatekeeper entirely - it falls back
	// to the raw-content wrapper, same as an undeclared/unknown language.
	m := decodeForGatekeeper("json", []byte("not valid json"))
	if m["content"] != "not valid json" {
		t.Errorf("expected malformed JSON to fall back to raw content, got %v", m)
	}
}

func TestDecodeForGatekeeper_LangIsCaseAndWhitespaceInsensitive(t *testing.T) {
	m := decodeForGatekeeper("  JSON  ", []byte(`{"a": 1}`))
	if m["a"] != float64(1) {
		t.Errorf("expected lang matching to be case/whitespace-insensitive, got %v", m)
	}
}

func TestValidateStructuredContent_ValidContentPasses(t *testing.T) {
	cases := []struct {
		lang string
		raw  string
	}{
		{"json", `{"replicas": 3}`},
		{"yaml", "replicas: 3\n"},
		{"toml", "replicas = 3\n"},
		{"", `{"replicas": 3}`}, // empty defaults to json
	}
	for _, c := range cases {
		if err := validateStructuredContent(c.lang, []byte(c.raw)); err != nil {
			t.Errorf("lang=%q: expected valid content to pass, got error: %v", c.lang, err)
		}
	}
}

func TestValidateStructuredContent_MalformedContentFails(t *testing.T) {
	cases := []struct {
		lang string
		raw  string
	}{
		{"json", "not valid json"},
		{"yaml", "not: valid: yaml: :"},
		{"toml", "not valid toml{{{"},
		{"", "not valid json"}, // empty defaults to json
	}
	for _, c := range cases {
		if err := validateStructuredContent(c.lang, []byte(c.raw)); err == nil {
			t.Errorf("lang=%q: expected malformed content to fail, got no error", c.lang)
		}
	}
}

func TestValidateStructuredContent_UnknownLangAlwaysPasses(t *testing.T) {
	// a lang with no registered decoder has nothing to enforce against -
	// this is what keeps free-text resources unrestricted.
	if err := validateStructuredContent("text", []byte("anything at all, not even structured")); err != nil {
		t.Errorf("expected an unknown lang to always pass, got error: %v", err)
	}
}
