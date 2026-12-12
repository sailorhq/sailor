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
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/go-playground/validator/v10"
)

const (
	gatekeeperTimeout     = 500 * time.Millisecond
	gatekeeperGracePeriod = 50 * time.Millisecond
)

// gatekeeperValidate is safe for concurrent use once built, per
// go-playground/validator's own docs, so it's shared across calls; the
// goja.Runtime backing each script run is not, so that's always fresh.
var gatekeeperValidate = validator.New()

//go:embed gatekeeplib/gatekeep.js
var gatekeepLibSource string

// gatekeepLibProgram/gatekeepResultsProgram/gatekeeperSetupRsProgram are
// compiled once and reused across every runGatekeeper call — goja.Program is
// safe to run on many different Runtimes, only the Runtime itself is
// call-specific.
var gatekeepLibProgram = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("gatekeep.js", gatekeepLibSource, false)
})

var gatekeepResultsProgram = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("gatekeep-results.js", "gatekeep.results()", false)
})

// gatekeeperSetupRsSnippet defines the `rs` global and recursively freezes
// it so a script can't mutate the resource data it's validating.
//
// rs is built via JSON.parse rather than a direct vm.Set of the Go map:
// goja exposes a Go map as a "host object" backed by reflection, and goja's
// Object.freeze explicitly refuses to freeze host objects (it can't make
// the underlying Go value read-only). Routing it through JSON turns rs into
// a genuine native JS object/array tree, which freezes normally — and as a
// side effect guarantees only JSON-safe values ever reach the script.
const gatekeeperSetupRsSnippet = `var rs = JSON.parse(__gatekeeperRsJSON);
(function deepFreeze(obj) {
	if (obj && typeof obj === 'object' && !Object.isFrozen(obj)) {
		Object.freeze(obj);
		for (var key in obj) {
			if (Object.prototype.hasOwnProperty.call(obj, key)) {
				deepFreeze(obj[key]);
			}
		}
	}
	return obj;
})(rs);`

var gatekeeperSetupRsProgram = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("setup-rs.js", gatekeeperSetupRsSnippet, false)
})

// GatekeeperMessage is one entry from gatekeep.results() — either a blocking
// validation failure (Severity "error", from a rule or gatekeep.assert) or a
// non-blocking one (Severity "warning", from gatekeep.warn).
type GatekeeperMessage struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Field    string `json:"field,omitempty"`
}

// runGatekeeper compiles and executes a Gatekeeper script against data.
//
// Unlike a traditional "call a function and use its return value" contract,
// Gatekeeper scripts call validator functions (required(...), email(...), a
// custom gatekeep.extend()'d rule, ...) as plain statements — each records
// its own failures into an internal accumulator rather than throwing or
// needing a return value, so a script can call several validators back to
// back and have every failure collected, not just the first. See
// gatekeeplib/gatekeep.js.
//
// The two return values carry different kinds of failure: messages are
// validator-recorded rejections of the data (a real validation failure to
// show the user, blocking or not depending on Severity), while err means the
// script itself is broken, unsafe, or took too long to run (an authoring
// problem, not a data problem).
func runGatekeeper(script string, data map[string]any) ([]GatekeeperMessage, error) {
	prog, err := goja.Compile("gatekeeper.js", script, false)
	if err != nil {
		return nil, fmt.Errorf("gatekeeper script has a syntax error: %w", err)
	}

	libProg, err := gatekeepLibProgram()
	if err != nil {
		return nil, fmt.Errorf("gatekeeper library failed to compile: %w", err)
	}

	setupRsProg, err := gatekeeperSetupRsProgram()
	if err != nil {
		return nil, fmt.Errorf("gatekeeper internal error: %w", err)
	}

	resultsProg, err := gatekeepResultsProgram()
	if err != nil {
		return nil, fmt.Errorf("gatekeeper internal error: %w", err)
	}

	rsJSON, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("gatekeeper script setup failed: %w", err)
	}

	vm := goja.New()
	if err := vm.Set("check", func(value any, tag string) (result bool) {
		// go-playground/validator panics (rather than returning an error)
		// when tag isn't a real validator tag expression (e.g. a message
		// string was passed by mistake instead of something like
		// "required,email") - re-panic with a message that makes clear
		// the problem is check()'s tag argument, not an opaque internal
		// failure. Still caught by the goroutine's recover() above.
		defer func() {
			if r := recover(); r != nil {
				panic(fmt.Sprintf("check(): %q is not a valid validator tag: %v", tag, r))
			}
		}()
		return gatekeeperValidate.Var(value, tag) == nil
	}); err != nil {
		return nil, fmt.Errorf("gatekeeper script setup failed: %w", err)
	}
	if err := vm.Set("__gatekeeperRsJSON", string(rsJSON)); err != nil {
		return nil, fmt.Errorf("gatekeeper script setup failed: %w", err)
	}

	type outcome struct {
		messages []GatekeeperMessage
		err      error
	}
	resultCh := make(chan outcome, 1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				resultCh <- outcome{err: fmt.Errorf("gatekeeper script panicked: %v", r)}
			}
		}()

		if _, err := vm.RunProgram(setupRsProg); err != nil {
			resultCh <- outcome{err: fmt.Errorf("gatekeeper internal error: %w", err)}
			return
		}

		if _, err := vm.RunProgram(libProg); err != nil {
			resultCh <- outcome{err: fmt.Errorf("gatekeeper library failed to initialize: %w", err)}
			return
		}

		if _, err := vm.RunProgram(prog); err != nil {
			resultCh <- outcome{err: describeGatekeeperErr(err)}
			return
		}

		result, err := vm.RunProgram(resultsProg)
		if err != nil {
			resultCh <- outcome{err: fmt.Errorf("gatekeeper internal error: %w", err)}
			return
		}

		messages, err := extractGatekeeperMessages(result)
		resultCh <- outcome{messages: messages, err: err}
	}()

	timer := time.NewTimer(gatekeeperTimeout)
	defer timer.Stop()

	select {
	case res := <-resultCh:
		return res.messages, res.err
	case <-timer.C:
		// goja's Interrupt isn't guaranteed to stop a pathological script
		// instantly, so give it a short grace window before giving up on it
		// entirely; a script that still won't yield leaks one goroutine
		// rather than blocking the request-handling path indefinitely.
		vm.Interrupt("gatekeeper script exceeded execution time limit")

		grace := time.NewTimer(gatekeeperGracePeriod)
		defer grace.Stop()

		select {
		case res := <-resultCh:
			return res.messages, res.err
		case <-grace.C:
			return nil, errors.New("gatekeeper script timed out")
		}
	}
}

// extractGatekeeperMessages converts gatekeep.results()' return value (a JS
// array of {severity, message} objects) into a Go []GatekeeperMessage.
func extractGatekeeperMessages(v goja.Value) ([]GatekeeperMessage, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, nil
	}

	arr, ok := v.Export().([]any)
	if !ok {
		return nil, fmt.Errorf("gatekeeper internal error: results() returned unexpected type %T", v.Export())
	}
	if len(arr) == 0 {
		return nil, nil
	}

	messages := make([]GatekeeperMessage, 0, len(arr))
	for _, item := range arr {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("gatekeeper internal error: results() entry has unexpected type %T", item)
		}
		msg := GatekeeperMessage{
			Severity: fmt.Sprintf("%v", record["severity"]),
			Message:  fmt.Sprintf("%v", record["message"]),
		}
		if field, ok := record["field"]; ok {
			msg.Field = fmt.Sprintf("%v", field)
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

// describeGatekeeperErr turns goja's internal error types into messages
// that make it clear the problem is in the script, not the submitted data.
func describeGatekeeperErr(err error) error {
	var exc *goja.Exception
	if errors.As(err, &exc) {
		return fmt.Errorf("gatekeeper script threw an exception: %s", exc.Error())
	}

	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		return errors.New("gatekeeper script timed out")
	}

	return fmt.Errorf("gatekeeper script error: %w", err)
}
