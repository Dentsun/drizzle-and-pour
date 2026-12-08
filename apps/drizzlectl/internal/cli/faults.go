package cli

import (
	"context"
	"encoding/json"
	"net/http"
)

// faults reads network-sim's fault switches, or replaces them with the JSON object given. network-sim checks the body,
// so a switch added there needs no change here.
func (a *app) faults(ctx context.Context, args []string) error {
	method, in := http.MethodGet, any(nil)
	switch {
	case len(args) == 1 && json.Valid([]byte(args[0])):
		method, in = http.MethodPut, json.RawMessage(args[0])
	case len(args) != 0:
		return usageError{`faults: give one JSON object, such as '{"duplicate_messages":true}', or nothing to read them`}
	}
	var out json.RawMessage
	if err := a.call(ctx, method, a.simURL+"/v1/faults", "", "", in, &out); err != nil {
		return err
	}
	a.printf("%s\n", out)
	return nil
}
