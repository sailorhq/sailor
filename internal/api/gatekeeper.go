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
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/go-playground/validator/v10"
	"github.com/sailorhq/sailor/internal/store"
)

// Gatekeeper is carried over from v0 unchanged by decision: gatekeeplib/
// gatekeep.js is a byte-identical copy and this wrapper preserves the same
// sandboxing, timeout and message semantics. v0's own test file ports here
// verbatim and passes, which is the evidence that "unchanged" is true rather
// than intended.

const (
	gatekeeperTimeout     = 500 * time.Millisecond
	gatekeeperGracePeriod = 50 * time.Millisecond
)

// gatekeeperValidate is safe for concurrent use once built, per
// go-playground/validator's docs, so it is shared across calls. The
// goja.Runtime backing each script run is not, so that is always fresh.
var gatekeeperValidate = validator.New()

//go:embed gatekeeplib/gatekeep.js
var gatekeepLibSource string

// Programs are compiled once and reused: a goja.Program is safe to run on
// many Runtimes, only the Runtime itself is call-specific.
var gatekeepLibProgram = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("gatekeep.js", gatekeepLibSource, false)
})

var gatekeepResultsProgram = sync.OnceValues(func() (*goja.Program, error) {
	return goja.Compile("gatekeep-results.js", "gatekeep.results()", false)
})

// gatekeeperSetupRsSnippet defines `rs` and recursively freezes it, so a
// script cannot mutate the data it is validating.
//
// rs is built via JSON.parse rather than vm.Set of the Go map because goja
// exposes a Go map as a reflection-backed host object, and Object.freeze
// explicitly refuses to freeze those — it cannot make the underlying Go value
// read-only. Routing through JSON produces a genuine native JS object tree,
// which freezes normally, and guarantees only JSON-safe values reach the
// script.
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

// GatekeeperMessage is one entry from gatekeep.results(): either a blocking
// failure (Severity "error", from a rule or gatekeep.assert) or a
// non-blocking one (Severity "warning", from gatekeep.warn).
type GatekeeperMessage struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Field    string `json:"field,omitempty"`
}

// runGatekeeper compiles and executes a script against data.
//
// Scripts do not return a verdict. They call validator functions as plain
// statements and each records its own failures into an accumulator, so a
// script can make several checks in a row and have EVERY failure collected
// rather than only the first.
//
// The two return values carry different kinds of failure: messages are the
// validators' rejections of the data (a real result to show the user,
// blocking or not depending on Severity), while err means the script itself
// is broken, unsafe or too slow — an authoring problem, not a data problem.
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
		// go-playground/validator PANICS rather than returning an error when
		// tag is not a real tag expression — e.g. a message string passed by
		// mistake instead of something like "required,email". Re-panic with a
		// message that makes clear the problem is check()'s tag argument
		// rather than an opaque internal failure. Still caught by the
		// goroutine's recover below.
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
		// goja's Interrupt is not guaranteed to stop a pathological script
		// instantly, so give it a short grace window. A script that still
		// will not yield leaks one goroutine rather than blocking the
		// request-handling path indefinitely.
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

// extractGatekeeperMessages converts gatekeep.results()' JS array into Go.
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

// describeGatekeeperErr turns goja's internal error types into messages that
// make clear the problem is in the script, not in the submitted data.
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

// splitGatekeeperMessages partitions results into blocking errors and
// non-blocking warnings.
//
// Only error-severity messages block. Warnings ride along on a successful
// response in the `warnings` array, which the console surfaces as a toast and
// the CLI ignores.
func splitGatekeeperMessages(messages []GatekeeperMessage) (blocking []string, warnings []string) {
	for _, m := range messages {
		if m.Severity == "warning" {
			warnings = append(warnings, m.Message)
			continue
		}
		blocking = append(blocking, m.Message)
	}
	return blocking, warnings
}

// runResourceGatekeeper runs a resource's script against content, returning
// blocking messages, warnings, and an error for a script that is itself
// broken.
//
// A resource with no script skips validation entirely — exactly as the system
// behaved before the feature existed.
//
// The error return is kept distinct from the blocking messages on purpose: a
// script that throws or times out is an AUTHORING failure, and reporting it
// as though the submitted content were invalid would send the user looking in
// the wrong place.
func (c *Core) runResourceGatekeeper(
	resource store.Resource, content []byte, secretData map[string]string,
) (blocking []string, warnings []string, err error) {
	script := strings.TrimSpace(resource.GatekeeperScript)
	if script == "" {
		return nil, nil, nil
	}

	var rs map[string]any
	if resource.Encrypted {
		rs = make(map[string]any, len(secretData))
		for k, v := range secretData {
			rs[k] = v
		}
	} else {
		rs = decodeForGatekeeper(resource.Lang, content)
	}

	messages, err := runGatekeeper(script, rs)
	if err != nil {
		// Surfaced to the caller as a 400 carrying the script's own error, so
		// the author can see what their script did.
		return nil, nil, &validationError{msg: err.Error()}
	}

	blocking, warnings = splitGatekeeperMessages(messages)
	return blocking, warnings, nil
}
