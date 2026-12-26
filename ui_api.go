//go:build !stage1

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/aws/smithy-go"
)

// apiWrite answers a write with the lines that the CLI prints.
type apiWrite struct {
	Output string `json:"output"`
}

// apiErr answers a failure. NeedYes says that the request goes through with "yes": true.
type apiErr struct {
	Error   string `json:"error"`
	Output  string `json:"output,omitempty"`
	NeedYes bool   `json:"need_yes,omitempty"`
}

// fresh is the account for one request. It has its own picture of the bucket: the requests of the UI do
// not share what they have read.
func (a *account) fresh() *account {
	b := *a
	b.objects = map[string]object{}
	b.verdicts = map[string]verdict{}
	return &b
}

// commandRun runs a command of the CLI with its output in a buffer. setup sets the arguments and flags.
func commandRun(ctx context.Context, a *account, fn func(context.Context, *call) error, setup func(*call)) (string, error) {
	out, _, err := runCall(ctx, a, fn, setup, false)
	return out, err
}

// jsonCommand is commandRun with --json: the output is the JSON of the command.
func jsonCommand(ctx context.Context, a *account, fn func(context.Context, *call) error, setup func(*call)) (json.RawMessage, error) {
	out, _, err := runCall(ctx, a, fn, setup, true)
	return json.RawMessage(out), err
}

func runCall(ctx context.Context, a *account, fn func(context.Context, *call) error, setup func(*call), asJSON bool) (string, bool, error) {
	var buf bytes.Buffer
	c := &call{account: a, out: &buf, json: asJSON, given: map[string]string{}}
	if setup != nil {
		setup(c)
	}
	err := fn(ctx, c)
	return strings.TrimRight(buf.String(), "\n"), buf.Len() > 0, err
}

// classify says which status an error of a command gets. A change by somebody else is 412, a refusal is
// 409, an error of AWS is 502, and the rest is a bad request. needYes: "yes": true goes through.
func classify(err error) (status int, needYes bool) {
	var changed changedError
	var refused refusal
	switch {
	case errors.As(err, &changed):
		return http.StatusPreconditionFailed, false
	case errors.As(err, &refused):
		return http.StatusConflict, refused.yes
	case errors.As(err, new(*smithy.OperationError)):
		return http.StatusBadGateway, false
	}
	return http.StatusBadRequest, false
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeAPIFail answers with the error of a command, and with what the command printed before it.
func writeAPIFail(w http.ResponseWriter, err error, out string) {
	status, needYes := classify(err)
	msg := err.Error()
	if a := advice(err); a != "" && status == http.StatusBadGateway {
		msg += "\n" + a
	}
	writeAPIJSON(w, status, apiErr{Error: msg, Output: out, NeedYes: needYes})
}

func writeAPIStatus(w http.ResponseWriter, status int, err error) {
	writeAPIJSON(w, status, apiErr{Error: err.Error()})
}

func decodeBody(r *http.Request, v any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("bad JSON: %w", err)
	}
	return nil
}

// matches fails with changedError when the object is not the version that the caller read.
func (a *account) matches(ctx context.Context, key, want string) error {
	old, err := a.read(ctx, key)
	if err != nil {
		return err
	}
	if !old.found {
		return fmt.Errorf("%s does not exist", key)
	}
	if old.etag != want {
		return changedError(key)
	}
	return nil
}

func validIDs(ids []string) error {
	if len(ids) == 0 {
		return errors.New("ids is required")
	}
	for _, id := range ids {
		if !validID.MatchString(id) {
			return fmt.Errorf("%q is not a valid instance id", id)
		}
	}
	return nil
}

func validDefinition(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("%q is not a valid definition name", name)
	}
	return nil
}

type instanceBody struct {
	IDs    []string `json:"ids"`
	Reboot bool     `json:"reboot"`
	Yes    bool     `json:"yes"`
}

// instanceVerbs are the actions of an instance, with the command that does each.
var instanceVerbs = map[string]func(context.Context, *call) error{
	"install":       riskier("install", true),
	"hold":          safer("hold", true),
	"local":         safer("local", true),
	"clear-install": safer("install", false),
	"clear-hold":    riskier("hold", false),
	"clear-local":   riskier("local", false),
	"reboot":        riskier("", false),
	"forget":        instanceForget,
}

// takesReboot are the actions whose command has the flag --reboot.
var takesReboot = map[string]bool{"install": true, "clear-install": true, "hold": true, "clear-hold": true, "local": true, "clear-local": true}

// validKeys refuses a key that the commands do not know. DEFINITION is only for an instance.
func validKeys(given map[string]string, instance bool) error {
	if len(given) == 0 {
		return errors.New("keys is required")
	}
	for k := range given {
		if !slices.Contains(keys, k) || (k == "DEFINITION" && !instance) {
			return fmt.Errorf("%q is not a key of this file", k)
		}
	}
	return nil
}

func runInstanceVerb(ctx context.Context, a *account, verb string, body instanceBody) (string, error) {
	fn, ok := instanceVerbs[verb]
	if !ok {
		return "", fmt.Errorf("unknown action %q", verb)
	}
	if err := validIDs(body.IDs); err != nil {
		return "", err
	}
	return commandRun(ctx, a, fn, func(c *call) {
		c.args = body.IDs
		c.reboot = body.Reboot
		c.yes = body.Yes
		c.typed = fmt.Sprintf("ec2-install-boot instance %s %s", verb, strings.Join(body.IDs, " "))
		if body.Reboot && takesReboot[verb] {
			c.typed += " --reboot"
		}
	})
}

type instanceSetBody struct {
	IDs  []string          `json:"ids"`
	Keys map[string]string `json:"keys"`
}

func runInstanceSet(ctx context.Context, a *account, body instanceSetBody) (string, error) {
	if err := validIDs(body.IDs); err != nil {
		return "", err
	}
	if err := validKeys(body.Keys, true); err != nil {
		return "", err
	}
	return commandRun(ctx, a, instanceSet, func(c *call) {
		c.args = body.IDs
		c.given = body.Keys
		c.typed = "ec2-install-boot instance set " + strings.Join(body.IDs, " ")
	})
}

type definitionWriteBody struct {
	Keys map[string]string `json:"keys"`
}

func runDefinitionWrite(ctx context.Context, a *account, fn func(context.Context, *call) error, name string, body definitionWriteBody) (string, error) {
	if err := validDefinition(name); err != nil {
		return "", err
	}
	if err := validKeys(body.Keys, false); err != nil {
		return "", err
	}
	return commandRun(ctx, a, fn, func(c *call) {
		c.args = []string{name}
		c.given = body.Keys
	})
}

// definitionDoc is definition show, with the version of the file for If-Match.
func definitionDoc(ctx context.Context, a *account, name string) (map[string]any, error) {
	if err := validDefinition(name); err != nil {
		return nil, err
	}
	data, err := jsonCommand(ctx, a, definitionShow, func(c *call) { c.args = []string{name} })
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	obj, err := a.read(ctx, definitionFile(name))
	if err != nil {
		return nil, err
	}
	doc["ETAG"] = obj.etag
	return doc, nil
}

// readScript reads scripts/NAME.
func readScript(ctx context.Context, a *account, name string) (object, error) {
	if !validName.MatchString(name) {
		return object{}, fmt.Errorf("%q is not a valid script name", name)
	}
	obj, err := a.read(ctx, scriptFile(name))
	if err == nil && !obj.found {
		err = fmt.Errorf("%s does not exist", scriptFile(name))
	}
	return obj, err
}
