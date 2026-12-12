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

// This file is a VERBATIM port of cmd/sailor/handlers/gatekeeper_test.go.
// Only the package declaration differs.
//
// That is deliberate and is the strongest compatibility evidence available
// for Gatekeeper: decision 2 of the rewrite is that Gatekeeper behaves
// identically, and the most convincing way to show it is for v0's own
// assertions to pass unmodified against the v1 implementation. The
// stdlib-style assertions are kept as-is for the same reason -- rewriting
// them in testify would make this a re-derivation rather than a port, and a
// re-derivation can only prove that v1 matches what I believed v0 did.
//
// gatekeeplib/gatekeep.js is likewise a byte-identical copy (verified by
// checksum), so the only thing actually being re-implemented here is the Go
// wrapper around goja.

import (
	"strings"
	"testing"
	"time"
)

func TestRunGatekeeper_Pass(t *testing.T) {
	script := `required('present');`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("expected no messages, got %v", messages)
	}
}

func TestRunGatekeeper_FailWithMessage(t *testing.T) {
	script := `gatekeep.assert(false, 'replicas must be set');`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Severity != "error" || messages[0].Message != "replicas must be set" {
		t.Errorf("expected [{error, %q}], got %v", "replicas must be set", messages)
	}
}

func TestRunGatekeeper_Warn(t *testing.T) {
	script := `gatekeep.warn(false, 'replica count unusually high');`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Severity != "warning" || messages[0].Message != "replica count unusually high" {
		t.Errorf("expected [{warning, %q}], got %v", "replica count unusually high", messages)
	}
}

func TestRunGatekeeper_WarningsOnlyStillPasses(t *testing.T) {
	// a script that only produces warnings (no error-severity messages) is
	// still a "pass" for callers that gate on blocking failures — only
	// gatekeep.assert()/rule failures should ever block.
	script := `
		gatekeep.warn(false, 'first warning');
		gatekeep.warn(false, 'second warning');
	`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected 2 warnings, got %v", messages)
	}
	for _, m := range messages {
		if m.Severity != "warning" {
			t.Errorf("expected every message to be a warning, got %+v", m)
		}
	}
}

func TestRunGatekeeper_MixedSeverity(t *testing.T) {
	script := `
		gatekeep.assert(false, 'blocking failure');
		gatekeep.warn(false, 'non-blocking warning');
	`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected 2 messages, got %v", messages)
	}
	var errors, warnings int
	for _, m := range messages {
		switch m.Severity {
		case "error":
			errors++
		case "warning":
			warnings++
		default:
			t.Errorf("unexpected severity %q", m.Severity)
		}
	}
	if errors != 1 || warnings != 1 {
		t.Errorf("expected 1 error and 1 warning, got %d errors and %d warnings", errors, warnings)
	}
}

func TestRunGatekeeper_FieldAwareMessage(t *testing.T) {
	script := `required.on('email', rs.email);`
	messages, err := runGatekeeper(script, map[string]any{"email": ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %v", messages)
	}
	if messages[0].Field != "email" {
		t.Errorf("expected field %q, got %q", "email", messages[0].Field)
	}
	if messages[0].Message != "email is required" {
		t.Errorf("expected message %q, got %q", "email is required", messages[0].Message)
	}

	// passing value: no message recorded at all.
	messages, err = runGatekeeper(script, map[string]any{"email": "present"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("expected no messages for a passing field-aware check, got %v", messages)
	}
}

func TestRunGatekeeper_FieldAwareMessage_NonRequiredRule(t *testing.T) {
	script := `email.on('contact', rs.contact);`
	messages, err := runGatekeeper(script, map[string]any{"contact": "not-an-email"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Field != "contact" || messages[0].Message != "contact is invalid (failed email)" {
		t.Errorf("unexpected result: %v", messages)
	}
}

func TestRunGatekeeper_FieldAwareMessage_OmitsFieldWhenGeneric(t *testing.T) {
	// the plain (non-.on) call form never sets field - proves the two forms
	// don't bleed into each other.
	script := `required(rs.missing);`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Field != "" {
		t.Errorf("expected no field on a generic call, got %v", messages)
	}
}

func TestRunGatekeeper_VariadicCallStillWorksAlongsideFieldAwareForm(t *testing.T) {
	// required(rs.a, rs.b) must keep meaning "check both values" - adding
	// .on() must not have changed the bare call's existing semantics.
	script := `required(rs.a, rs.b);`
	messages, err := runGatekeeper(script, map[string]any{"a": "present", "b": ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected exactly 1 failure (only rs.b is missing), got %d: %v", len(messages), messages)
	}
}

func TestRunGatekeeper_FieldAwareCrossFieldMessage(t *testing.T) {
	script := `eqField(rs, 'password', 'confirmPassword');`
	messages, err := runGatekeeper(script, map[string]any{"password": "a", "confirmPassword": "b"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Field != "password" {
		t.Errorf("expected field %q on a cross-field failure, got %v", "password", messages)
	}
}

func TestRunGatekeeper_RuleFailuresAreErrors(t *testing.T) {
	// built-in rule failures (as opposed to explicit gatekeep.warn calls)
	// must always be blocking, never silently downgraded to warnings.
	script := `required(rs.missing);`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0].Severity != "error" {
		t.Fatalf("expected a single error-severity message, got %v", messages)
	}
}

func TestRunGatekeeper_MultipleValidatorCallsCollectAllFailures(t *testing.T) {
	// this is the whole point of the accumulator design: a script that
	// calls several validators should see every failure, not just the
	// first one (which is what a throw-on-failure model would give you).
	script := `
		required(rs.email);
		email(rs.email);
		ipv4(rs.ip);
	`
	messages, err := runGatekeeper(script, map[string]any{"email": "", "ip": "not-an-ip"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// required(rs.email) fails, email(rs.email) fails, ipv4(rs.ip) fails = 3
	if len(messages) != 3 {
		t.Fatalf("expected 3 collected failures, got %d: %v", len(messages), messages)
	}
}

func TestRunGatekeeper_VariadicArguments(t *testing.T) {
	// required(a, b) must check each argument independently.
	script := `required(rs.a, rs.b);`
	messages, err := runGatekeeper(script, map[string]any{"a": "present", "b": ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected exactly 1 failure (only rs.b is missing), got %d: %v", len(messages), messages)
	}
}

func TestRunGatekeeper_ScriptCompletionValueIsIgnored(t *testing.T) {
	// the script's own completion value is not part of the contract at
	// all — only gatekeep.results() (the accumulator) matters. A script
	// that "returns" something and calls no validators still passes.
	script := `42;`
	messages, err := runGatekeeper(script, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("expected no messages, got %v", messages)
	}
}

func TestRunGatekeeper_ThrownException(t *testing.T) {
	script := `throw new Error("boom");`
	messages, err := runGatekeeper(script, map[string]any{})
	if err == nil {
		t.Fatalf("expected an error")
	}
	if messages != nil {
		t.Errorf("expected no messages alongside a script error, got %v", messages)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("expected error to mention %q, got %q", "boom", err.Error())
	}
}

func TestRunGatekeeper_SyntaxError(t *testing.T) {
	script := `if (true) {`
	_, err := runGatekeeper(script, map[string]any{})
	if err == nil {
		t.Fatalf("expected a syntax error")
	}
	if !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("expected error to mention a syntax error, got %q", err.Error())
	}
}

func TestRunGatekeeper_Timeout(t *testing.T) {
	script := `while (true) {}`

	start := time.Now()
	_, err := runGatekeeper(script, map[string]any{})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected a timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected a timeout error, got %q", err.Error())
	}
	if elapsed > time.Second {
		t.Errorf("expected the call to return within a bounded window, took %s", elapsed)
	}
}

func TestRunGatekeeper_ForbiddenGlobal(t *testing.T) {
	script := `fetch("https://example.com");`
	_, err := runGatekeeper(script, map[string]any{})
	if err == nil {
		t.Fatalf("expected an error since fetch is not a bound global")
	}
	if !strings.Contains(err.Error(), "exception") {
		t.Errorf("expected a script-exception error, got %q", err.Error())
	}
}

func TestRunGatekeeper_CheckHelper(t *testing.T) {
	script := `gatekeep.assert(check(rs.email, "required,email"), 'email must be a valid email address');`

	messages, err := runGatekeeper(script, map[string]any{"email": "not-an-email"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected the check() helper to reject an invalid email, got %v", messages)
	}

	messages, err = runGatekeeper(script, map[string]any{"email": "user@example.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("expected the check() helper to accept a valid email, got %v", messages)
	}
}

func TestRunGatekeeper_CheckHelper_InvalidTagReportsClearError(t *testing.T) {
	// a common authoring mistake: passing a free-text message as check()'s
	// tag argument instead of a real go-validator tag expression (that's
	// what gatekeep.assert's message argument is for). go-validator panics
	// on an unregistered tag - this must surface as a clear, actionable
	// error mentioning check(), not an opaque "script panicked" message.
	script := `check(rs.v, 'sequence count should be less than 2 always');`
	_, err := runGatekeeper(script, map[string]any{"v": "x"})
	if err == nil {
		t.Fatalf("expected an error for an invalid validator tag")
	}
	if !strings.Contains(err.Error(), "check()") {
		t.Errorf("expected the error to mention check(), got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "not a valid validator tag") {
		t.Errorf("expected the error to explain the tag is invalid, got %q", err.Error())
	}
}

func TestRunGatekeeper_RsIsFrozen(t *testing.T) {
	script := `
		rs.email = "attacker@example.com";
		email(rs.email);
	`
	// rs.email starts invalid; if the write above silently no-ops (frozen),
	// the email() check below still sees the original invalid value and
	// fails. If freezing didn't work, the write would "succeed" and the
	// check would pass instead.
	messages, err := runGatekeeper(script, map[string]any{"email": "not-an-email"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected rs to be frozen (write should have been a no-op), got messages: %v", messages)
	}
}

func TestRunGatekeeper_Extend(t *testing.T) {
	script := `
		gatekeep.extend('isEven', function (v) { return v % 2 === 0; });
		isEven(rs.replicas);
	`
	messages, err := runGatekeeper(script, map[string]any{"replicas": 3})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected the custom rule to reject an odd number, got %v", messages)
	}

	messages, err = runGatekeeper(script, map[string]any{"replicas": 4})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("expected the custom rule to accept an even number, got %v", messages)
	}
}

func TestRunGatekeeper_PrebuiltRules(t *testing.T) {
	cases := []struct {
		name   string
		script string
		data   map[string]any
		pass   bool
	}{
		{"required pass", `required(rs.v);`, map[string]any{"v": "x"}, true},
		{"required fail", `required(rs.v);`, map[string]any{"v": ""}, false},
		{"email pass", `email(rs.v);`, map[string]any{"v": "user@example.com"}, true},
		{"email fail", `email(rs.v);`, map[string]any{"v": "not-an-email"}, false},
		{"url pass", `url(rs.v);`, map[string]any{"v": "https://example.com"}, true},
		{"url fail", `url(rs.v);`, map[string]any{"v": "not a url"}, false},
		{"ipv4 pass", `ipv4(rs.v);`, map[string]any{"v": "10.0.0.1"}, true},
		{"ipv4 fail", `ipv4(rs.v);`, map[string]any{"v": "10.0.0.999"}, false},
		{"min pass", `min(3, rs.v);`, map[string]any{"v": 5}, true},
		{"min fail", `min(3, rs.v);`, map[string]any{"v": 1}, false},
		{"max pass", `max(3, rs.v);`, map[string]any{"v": 2}, true},
		{"max fail", `max(3, rs.v);`, map[string]any{"v": 5}, false},
		{"oneOf pass", `oneOf(['prod', 'staging'], rs.v);`, map[string]any{"v": "prod"}, true},
		{"oneOf fail", `oneOf(['prod', 'staging'], rs.v);`, map[string]any{"v": "dev"}, false},
		{"creditCard pass (Luhn valid)", `creditCard(rs.v);`, map[string]any{"v": "4111111111111111"}, true},
		{"creditCard fail (Luhn invalid)", `creditCard(rs.v);`, map[string]any{"v": "4111111111111112"}, false},

		{"type string pass", `type('string', rs.v);`, map[string]any{"v": "x"}, true},
		{"type string fail", `type('string', rs.v);`, map[string]any{"v": 42}, false},
		{"type number pass", `type('number', rs.v);`, map[string]any{"v": 42}, true},
		{"type boolean pass", `type('boolean', rs.v);`, map[string]any{"v": true}, true},
		{"type array pass", `type('array', rs.v);`, map[string]any{"v": []any{1, 2}}, true},
		{"type array fail on plain object", `type('array', rs.v);`, map[string]any{"v": map[string]any{}}, false},
		{"type object pass", `type('object', rs.v);`, map[string]any{"v": map[string]any{}}, true},
		{"type object fail on array", `type('object', rs.v);`, map[string]any{"v": []any{}}, false},
		{"type null pass", `type('null', rs.v);`, map[string]any{"v": nil}, true},
		{"type undefined pass on missing key", `type('undefined', rs.missing);`, map[string]any{}, true},

		{"distinct pass", `distinct(rs.v);`, map[string]any{"v": []any{"a", "b", "c"}}, true},
		{"distinct fail on duplicate", `distinct(rs.v);`, map[string]any{"v": []any{"a", "b", "a"}}, false},
		{"distinct fail on non-array", `distinct(rs.v);`, map[string]any{"v": "not-an-array"}, false},
		{"distinct treats number 1 and string 1 as different", `distinct(rs.v);`, map[string]any{"v": []any{1, "1"}}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			messages, err := runGatekeeper(tc.script, tc.data)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			passed := len(messages) == 0
			if passed != tc.pass {
				t.Errorf("expected pass=%v, got pass=%v (messages: %v)", tc.pass, passed, messages)
			}
		})
	}
}
