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
	"strings"
)

// apiWrite answers a write with the CLI lines on stdout.
type apiWrite struct {
	Output string `json:"output"`
}

func jsonCommand(ctx context.Context, a *account, fn func(context.Context, *call) error, setup func(*call)) (json.RawMessage, string, error) {
	var buf bytes.Buffer
	c := &call{account: a, out: &buf, json: true, given: map[string]string{}}
	if setup != nil {
		setup(c)
	}
	err := fn(ctx, c)
	out := strings.TrimRight(buf.String(), "\n")
	if len(buf.Bytes()) > 0 {
		return json.RawMessage(buf.Bytes()), out, err
	}
	return nil, out, err
}

func jsonCheckAPI(ctx context.Context, a *account) (json.RawMessage, string, error) {
	var buf bytes.Buffer
	c := &call{account: a, out: &buf, json: true}
	err := check(ctx, c)
	out := strings.TrimRight(buf.String(), "\n")
	if len(buf.Bytes()) == 0 {
		return nil, out, err
	}
	return json.RawMessage(buf.Bytes()), out, err
}

func commandRun(ctx context.Context, a *account, fn func(context.Context, *call) error, setup func(*call)) (string, error) {
	var buf bytes.Buffer
	c := &call{account: a, out: &buf, given: map[string]string{}}
	if setup != nil {
		setup(c)
	}
	err := fn(ctx, c)
	return strings.TrimRight(buf.String(), "\n"), err
}

func classifyAPI(err error, out string) (int, bool) {
	if err == nil {
		return http.StatusOK, false
	}
	var changed changedError
	if errors.As(err, &changed) {
		return http.StatusPreconditionFailed, false
	}
	msg := err.Error()
	if strings.Contains(msg, "To go on:") || strings.Contains(msg, "To reboot after a warning:") {
		return http.StatusConflict, true
	}
	if strings.Contains(msg, "nothing was written") || strings.Contains(msg, "nothing was deleted") ||
		strings.Contains(msg, "nothing was rebooted") || strings.Contains(msg, "not every file was written") ||
		strings.Contains(msg, "the files are written, but") {
		return http.StatusConflict, false
	}
	if isAWS(err) {
		return http.StatusBadGateway, false
	}
	return http.StatusBadRequest, false
}

func isAWS(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.HasPrefix(s, "write s3://") || strings.HasPrefix(s, "delete s3://") ||
		strings.Contains(s, "ec2:") || strings.Contains(s, "ssm:") || strings.HasPrefix(s, "read s3://") ||
		advice(err) != ""
}

type apiErr struct {
	Error   string `json:"error"`
	Output  string `json:"output,omitempty"`
	NeedYes bool   `json:"need_yes,omitempty"`
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeAPIFail(w http.ResponseWriter, status int, err error, out string, needYes bool) {
	msg := err.Error()
	if a := advice(err); a != "" && status == http.StatusBadGateway {
		msg = msg + "\n" + a
	}
	writeAPIJSON(w, status, apiErr{Error: msg, Output: out, NeedYes: needYes})
}

func decodeBody(r *http.Request, max int64, v any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, max))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("bad JSON: %w", err)
	}
	return nil
}

func checkEtag(key, got, want string) error {
	if want == "" {
		return fmt.Errorf("If-Match is required")
	}
	if got != want {
		return changedError(key)
	}
	return nil
}

type instanceBody struct {
	IDs    []string `json:"ids"`
	Reboot bool     `json:"reboot"`
	Yes    bool     `json:"yes"`
}

func (b instanceBody) ids() ([]string, error) {
	if len(b.IDs) == 0 {
		return nil, fmt.Errorf("ids is required")
	}
	for _, id := range b.IDs {
		if !validID.MatchString(id) {
			return nil, fmt.Errorf("%q is not a valid instance id", id)
		}
	}
	return b.IDs, nil
}

func runInstanceVerb(ctx context.Context, a *account, verb string, body instanceBody) (string, error) {
	ids, err := body.ids()
	if err != nil {
		return "", err
	}
	var fn func(context.Context, *call) error
	switch verb {
	case "install":
		fn = riskier("install", true)
	case "hold":
		fn = safer("hold", true)
	case "local":
		fn = safer("local", true)
	case "clear-install":
		fn = safer("install", false)
	case "clear-hold":
		fn = riskier("hold", false)
	case "clear-local":
		fn = riskier("local", false)
	case "reboot":
		fn = riskier("", false)
	case "forget":
		fn = instanceForget
	default:
		return "", fmt.Errorf("unknown action %q", verb)
	}
	typed := fmt.Sprintf("ec2-install-boot instance %s %s", verb, strings.Join(ids, " "))
	return commandRun(ctx, a, fn, func(c *call) {
		c.args = ids
		c.reboot = body.Reboot
		c.yes = body.Yes
		c.typed = typed
		if verb == "reboot" {
			c.reboot = true
		}
		if verb == "forget" {
			c.reboot = false
		}
	})
}

type instanceSetBody struct {
	IDs  []string          `json:"ids"`
	Keys map[string]string `json:"keys"`
}

func runInstanceSet(ctx context.Context, a *account, body instanceSetBody) (string, error) {
	if len(body.IDs) == 0 {
		return "", fmt.Errorf("ids is required")
	}
	if len(body.Keys) == 0 {
		return "", fmt.Errorf("keys is required")
	}
	for _, id := range body.IDs {
		if !validID.MatchString(id) {
			return "", fmt.Errorf("%q is not a valid instance id", id)
		}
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

func runDefinitionCreate(ctx context.Context, a *account, name string, body definitionWriteBody) (string, error) {
	if !validName.MatchString(name) {
		return "", fmt.Errorf("%q is not a valid definition name", name)
	}
	if len(body.Keys) == 0 {
		return "", fmt.Errorf("keys is required")
	}
	return commandRun(ctx, a, definitionCreate, func(c *call) {
		c.args = []string{name}
		c.given = body.Keys
	})
}

func runDefinitionSet(ctx context.Context, a *account, name string, ifMatch string, body definitionWriteBody) (string, error) {
	if !validName.MatchString(name) {
		return "", fmt.Errorf("%q is not a valid definition name", name)
	}
	if len(body.Keys) == 0 {
		return "", fmt.Errorf("keys is required")
	}
	key := definitionFile(name)
	old, err := a.read(ctx, key)
	if err != nil {
		return "", err
	}
	if !old.found {
		return "", fmt.Errorf("%s does not exist", key)
	}
	if err := checkEtag(key, old.etag, ifMatch); err != nil {
		return "", err
	}
	return commandRun(ctx, a, definitionSet, func(c *call) {
		c.args = []string{name}
		c.given = body.Keys
	})
}

func definitionShowJSON(ctx context.Context, a *account, name string) (json.RawMessage, string, error) {
	data, out, err := jsonCommand(ctx, a, definitionShow, func(c *call) { c.args = []string{name} })
	key := definitionFile(name)
	obj, rerr := a.read(ctx, key)
	if rerr != nil {
		return data, out, errors.Join(err, rerr)
	}
	if obj.found && len(data) > 0 {
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) == nil {
			m["ETAG"] = json.RawMessage(mustJSON(obj.etag))
			data, _ = json.Marshal(m)
		}
	}
	return data, out, err
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func scriptShowMeta(ctx context.Context, a *account, name string) (body string, etag string, err error) {
	if !validName.MatchString(name) {
		return "", "", fmt.Errorf("%q is not a valid script name", name)
	}
	obj, err := a.read(ctx, scriptFile(name))
	if err != nil {
		return "", "", err
	}
	if !obj.found {
		return "", "", fmt.Errorf("%s does not exist", scriptFile(name))
	}
	return string(obj.data), obj.etag, nil
}

func machinesUsingDefinition(ctx context.Context, a *account, name string) ([]string, error) {
	machines, err := a.fleet(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range machines {
		if a.uses(m) && m.definition == name {
			ids = append(ids, m.id)
		}
	}
	return ids, nil
}