//go:build !stage1

package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gear2000/ec2-install-boot/test/fakeaws"
)

// ui is the handler of the UI over the fake AWS of a world.
type ui struct {
	*world
	handler http.Handler
}

func newUI(t *testing.T) ui {
	w := newWorld(t)
	a, err := openAccount(context.Background(), fakeaws.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	h, err := uiHandler(a)
	if err != nil {
		t.Fatal(err)
	}
	return ui{w, h}
}

// reply is an answer of the API.
type reply struct {
	status int
	body   string
	header http.Header
}

func (r reply) json() map[string]any {
	var v map[string]any
	_ = json.Unmarshal([]byte(r.body), &v)
	return v
}

func (u ui) send(req *http.Request) reply {
	u.t.Helper()
	if req.Host == "example.com" {
		req.Host = "127.0.0.1:8484"
	}
	rec := httptest.NewRecorder()
	u.handler.ServeHTTP(rec, req)
	return reply{rec.Code, rec.Body.String(), rec.Header()}
}

func (u ui) call(method, path, body string, header ...string) reply {
	u.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return u.send(req)
}

// want checks the status and the words in the body.
func (u ui) want(r reply, status int, words ...string) reply {
	u.t.Helper()
	if r.status != status {
		u.t.Errorf("status %d, want %d: %s", r.status, status, r.body)
	}
	for _, word := range words {
		if !strings.Contains(r.body, word) {
			u.t.Errorf("the answer has no %q: %s", word, r.body)
		}
	}
	return r
}

// needsYes checks that the API refuses and says that "yes": true goes on, and that it wrote and rebooted nothing.
func (u ui) needsYes(path, body string, words ...string) {
	u.t.Helper()
	before := u.bucket()
	u.Calls()
	r := u.want(u.call("POST", path, body), http.StatusConflict, words...)
	if r.json()["need_yes"] != true {
		u.t.Errorf("%s: no need_yes: %s", path, r.body)
	}
	if !maps.Equal(before, u.bucket()) {
		u.t.Errorf("%s changed the bucket without yes", path)
	}
	u.rebooted(path)
}

// refuses checks that the API refuses and that "yes": true does not go on.
func (u ui) refuses(path, body string, words ...string) {
	u.t.Helper()
	before := u.bucket()
	u.Calls()
	r := u.want(u.call("POST", path, body), http.StatusConflict, words...)
	if r.json()["need_yes"] == true {
		u.t.Errorf("%s: need_yes for a refusal that yes does not pass: %s", path, r.body)
	}
	if !maps.Equal(before, u.bucket()) {
		u.t.Errorf("%s changed the bucket", path)
	}
	u.rebooted(path)
}

func TestUIPages(t *testing.T) {
	u := newUI(t)
	for _, name := range []string{"/", "/app.js", "/app.css"} {
		u.want(u.call("GET", name, ""), http.StatusOK)
	}
	if got := u.call("GET", "/", "").header.Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Errorf("Content-Security-Policy is %q", got)
	}
}

func TestUIRefusesOtherHostAndOrigin(t *testing.T) {
	u := newUI(t)
	for _, host := range []string{"evil.example:8484", "127.0.0.1.evil.example", "[::1]:8484"} {
		req := httptest.NewRequest("GET", "/api/instances", nil)
		req.Host = host
		u.want(u.send(req), http.StatusForbidden, "Host")
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "evil.example"
	u.want(u.send(req), http.StatusForbidden)

	u.Calls()
	for _, header := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}} {
		req := httptest.NewRequest("POST", "/api/instances/install", strings.NewReader(`{"ids":["i-1"],"yes":true}`))
		req.Header.Set(header[0], header[1])
		u.want(u.send(req), http.StatusForbidden, "another website")
	}
	if _, found := u.bucket()["instances/i-1/install"]; found {
		t.Fatal("a request from another website wrote install")
	}
	// The page itself, from its own address.
	req = httptest.NewRequest("POST", "/api/instances/hold", strings.NewReader(`{"ids":["i-1"]}`))
	req.Header.Set("Origin", "http://127.0.0.1:8484")
	u.want(u.send(req), http.StatusOK)
}

func TestUIReads(t *testing.T) {
	u := newUI(t)
	u.want(u.call("GET", "/api/bucket", ""), 200, fakeaws.Bucket, "eu-west-1")
	u.want(u.call("GET", "/api/version", ""), 200, "commit")
	u.want(u.call("GET", "/api/instances", ""), 200, `"INSTANCE_ID": "i-1"`)
	u.want(u.call("GET", "/api/instances?definition=default", ""), 200, `"i-1"`)
	u.want(u.call("GET", "/api/instances/i-1", ""), 200, `"NEXT_BOOT"`, `"STAGE1_IMAGE_FROM"`)
	u.want(u.call("GET", "/api/definitions", ""), 200, "default")
	u.want(u.call("GET", "/api/scripts", ""), 200, "[]")
	r := u.want(u.call("GET", "/api/check", ""), 200, `"FINDINGS"`)
	if r.json()["INSTANCES"] != float64(1) {
		t.Errorf("check: %s", r.body)
	}
	u.want(u.call("GET", "/api/instances/i-99", ""), 400, "EC2 does not know i-99")
	u.want(u.call("GET", "/api/instances/x", ""), 400, "not a valid instance id")
	u.want(u.call("GET", "/api/definitions/nope", ""), 400, "does not exist")
	u.want(u.call("GET", "/api/scripts/nope.sh", ""), 400, "does not exist")
	u.want(u.call("GET", "/api/instances?definition=nope", ""), 400, "does not exist")
}

// A request sees the bucket as it is, not as an earlier request saw it.
func TestUIReadsAgain(t *testing.T) {
	u := newUI(t)
	u.want(u.call("GET", "/api/definitions/default", ""), 200, u.two)
	u.write(defaultFile, "STAGE1_IMAGE="+u.one+"\nSTAGE2_IMAGE="+u.two+"\nTRANSITION=kexec\n")
	u.want(u.call("GET", "/api/definitions/default", ""), 200, "kexec")
}

func TestUIInstanceActions(t *testing.T) {
	u := newUI(t)
	u.want(u.call("POST", "/api/instances/hold", `{"ids":["i-1"]}`), 200, "i-1: hold is set")
	u.has("instances/i-1/hold", true)
	u.want(u.call("POST", "/api/instances/clear-hold", `{"ids":["i-1"]}`), 200, "hold is removed")
	u.want(u.call("POST", "/api/instances/local", `{"ids":["i-1"]}`), 200, "local is set")
	u.want(u.call("POST", "/api/instances/clear-local", `{"ids":["i-1"]}`), 200, "local is removed")
	u.want(u.call("POST", "/api/instances/install", `{"ids":["i-1"]}`), 200, "wipes disk 1, installs "+u.two)
	u.has("instances/i-1/install", true)
	u.want(u.call("POST", "/api/instances/clear-install", `{"ids":["i-1"]}`), 200, "install is removed")
	u.Calls()
	u.want(u.call("POST", "/api/instances/install", `{"ids":["i-1"],"reboot":true}`), 200, "i-1: rebooted")
	u.rebooted("install --reboot", "i-1")
	u.want(u.call("POST", "/api/instances/clear-install", `{"ids":["i-1"]}`), 200)
	u.want(u.call("POST", "/api/instances/reboot", `{"ids":["i-1"]}`), 200, "i-1: rebooted")
	u.want(u.call("PUT", "/api/instances", `{"ids":["i-1"],"keys":{"TRANSITION":"kexec"}}`), 200, "TRANSITION")
	if got := u.bucket()["instances/i-1/definition.env"]; got != "TRANSITION=kexec\n" {
		t.Errorf("the own file is %q", got)
	}
	u.want(u.call("PUT", "/api/instances", `{"ids":["i-1"],"keys":{"TRANSITION":""}}`), 200)
	u.want(u.call("POST", "/api/instances/hold", `{"ids":["i-1"]}`), 200)
	u.want(u.call("POST", "/api/instances/clear-hold", `{"ids":["i-1"]}`), 200)
	u.want(u.call("POST", "/api/instances/forget", `{"ids":["i-1"]}`), 200, "deleted")
}

// Each refusal of the CLI, once: the same sentence, a status, and nothing written.
func TestUIRefusals(t *testing.T) {
	u := newUI(t)
	u.Instances["i-2"] = fakeaws.New("")
	u.Instances["i-3"] = fakeaws.New("")
	u.Instances["i-3"].State = "stopped"

	// What "yes": true passes.
	u.write("instances/i-1/hold", "")
	u.needsYes("/api/instances/install", `{"ids":["i-1"]}`, "hold is set, so nothing will be installed", "instance install i-1 --yes")
	u.needsYes("/api/instances/hold", `{"ids":["i-1"],"reboot":true}`, "was on hold already", "To reboot after a warning")
	u.needsYes("/api/instances/reboot", `{"ids":["i-1"]}`, "it is on hold since", "instance reboot i-1 --yes")
	u.ok("instance clear-hold i-1")
	u.needsYes("/api/instances/install", `{"ids":["i-1","i-2"]}`, "this is for 2 instances", "INSTANCE_ID")
	u.needsYes("/api/instances/reboot", `{"ids":["i-1","i-2"]}`, "this is for 2 instances")
	// The command that is suggested has the flags of the request: --reboot where the command takes it.
	u.needsYes("/api/instances/install", `{"ids":["i-1","i-2"],"reboot":true}`, "instance install i-1 i-2 --reboot --yes")
	u.needsYes("/api/instances/reboot", `{"ids":["i-1","i-2"],"reboot":true}`, "instance reboot i-1 i-2 --yes")
	// hold writes first, and only the reboot waits for yes.
	r := u.want(u.call("POST", "/api/instances/hold", `{"ids":["i-1","i-2"],"reboot":true}`), http.StatusConflict, "it would reboot 2 instances")
	if r.json()["need_yes"] != true {
		t.Errorf("no need_yes: %s", r.body)
	}
	u.rebooted("hold of 2 instances")
	u.ok("instance clear-hold i-1 i-2")
	u.want(u.call("POST", "/api/instances/install", `{"ids":["i-1","i-2"],"yes":true}`), 200, "i-2: install is set")
	u.ok("instance clear-install i-1 i-2")

	// What it does not pass.
	u.want(u.call("POST", "/api/instances/install", `{"ids":["i-1"]}`), 200)
	for _, verb := range []string{"reboot", "clear-hold", "clear-local"} {
		u.refuses("/api/instances/"+verb, `{"ids":["i-1"],"reboot":true,"yes":true}`, "pending install", "instance clear-install i-1")
	}
	u.ok("instance clear-install i-1")
	u.refuses("/api/instances/install", `{"ids":["i-99"],"yes":true}`, "nothing was written", "EC2 does not know i-99")
	u.refuses("/api/instances/reboot", `{"ids":["i-3"],"yes":true}`, "i-3: it is stopped, so it cannot be rebooted")
	u.Instances["i-2"].NoProfile = true
	u.refuses("/api/instances/install", `{"ids":["i-2"],"yes":true}`, "i-2: it has no instance profile")
	u.write("instances/i-1/definition.env", "STAGE2_IMAGE="+u.two+"x\n")
	u.refuses("/api/instances/install", `{"ids":["i-1"],"yes":true}`, "the registry does not give the image")
	u.write("instances/i-1/definition.env", "")
	u.write("instances/i-1/hold", "")
	u.refuses("/api/instances/forget", `{"ids":["i-1"]}`, "has hold or install")
	r = u.want(u.call("POST", "/api/instances/hold", `{"ids":["i-99"]}`), http.StatusConflict, "this has no effect on that machine")
	if r.json()["need_yes"] == true {
		t.Errorf("need_yes for a machine that EC2 does not know: %s", r.body)
	}

	// A machine that is not running cannot be rebooted, with yes or without.
	u.ok("instance clear-hold i-1")
	r = u.want(u.call("POST", "/api/instances/hold", `{"ids":["i-3"],"reboot":true,"yes":true}`), http.StatusConflict, "i-3 is stopped")
	if r.json()["need_yes"] == true {
		t.Errorf("need_yes for a machine that is stopped: %s", r.body)
	}
	u.ok("instance clear-hold i-3")

	// A pending install and no reboot: clear-hold is a warning, which yes passes.
	u.ok("instance hold i-1")
	u.ok("instance install i-1 --yes")
	u.needsYes("/api/instances/clear-hold", `{"ids":["i-1"]}`, "a pending install", "would wipe disk 1")
	u.want(u.call("POST", "/api/instances/clear-hold", `{"ids":["i-1"],"yes":true}`), 200, "hold is removed")
	u.ok("instance clear-install i-1")
	u.write("instances/i-1/hold", "")

	// The definition and the scripts.
	u.refusesOther("DELETE", "/api/definitions/default", "in use by", "i-1")
	u.write("scripts/fix.sh", "#!/bin/sh\n")
	u.write(defaultFile, "STAGE1_IMAGE="+u.one+"\nSTAGE2_IMAGE="+u.two+"\nSTAGE0_SCRIPTS=fix.sh\n")
	u.refusesOther("DELETE", "/api/scripts/fix.sh", "is named by", defaultFile)
	u.write("definitions/broken/definition.env", "TRANSITION=fly\n")
	u.refusesOther("DELETE", "/api/scripts/fix.sh", "cannot be read", "definitions/broken/definition.env")
	u.write("definitions/broken/definition.env", "")
	r = u.want(u.call("PUT", "/api/scripts/fix.sh", "#!/bin/sh\necho 2\n"), http.StatusConflict, "has other content", "script set fix.sh FILE --yes")
	if r.json()["need_yes"] != true {
		t.Errorf("no need_yes: %s", r.body)
	}
	u.want(u.call("PUT", "/api/scripts/fix.sh?yes=true", "#!/bin/sh\necho 2\n"), 200, "written to scripts/fix.sh")
}

// refusesOther is refuses for a request that is not an action of an instance.
func (u ui) refusesOther(method, path string, words ...string) {
	u.t.Helper()
	before := u.bucket()
	r := u.want(u.call(method, path, ""), http.StatusConflict, words...)
	if r.json()["need_yes"] == true || !maps.Equal(before, u.bucket()) {
		u.t.Errorf("%s %s: %s", method, path, r.body)
	}
}

func TestUIBadRequests(t *testing.T) {
	u := newUI(t)
	u.want(u.call("POST", "/api/instances/hold", `{`), 400, "bad JSON")
	u.want(u.call("POST", "/api/instances/hold", `{"ids":[]}`), 400, "ids is required")
	u.want(u.call("POST", "/api/instances/hold", `{"ids":["web"]}`), 400, "not a valid instance id")
	u.want(u.call("POST", "/api/instances/dance", `{"ids":["i-1"]}`), 400, "unknown action")
	u.want(u.call("PUT", "/api/instances", `{"ids":["i-1"],"keys":{}}`), 400, "keys is required")
	u.want(u.call("PUT", "/api/instances", `{"ids":["i-1"],"keys":{"TRANSITION":"fly"}}`), 400, "TRANSITION")
	// A key that no command knows is refused, and nothing is written.
	before := u.bucket()
	u.want(u.call("PUT", "/api/instances", `{"ids":["i-1"],"keys":{"STAGE0_SCRIPT":"x.sh"}}`), 400, "STAGE0_SCRIPT", "is not a key of this file")
	u.want(u.call("POST", "/api/definitions/new", `{"keys":{"STAGE0_SCRIPT":"x.sh"}}`), 400, "STAGE0_SCRIPT", "is not a key of this file")
	u.want(u.call("POST", "/api/definitions/new", `{"keys":{"DEFINITION":"default"}}`), 400, "DEFINITION", "is not a key of this file")
	etag, _ := u.want(u.call("GET", "/api/definitions/default", ""), 200).json()["ETAG"].(string)
	u.want(u.call("PUT", "/api/definitions/default", `{"keys":{"DEFINITION":"default"}}`, "If-Match", etag), 400, "DEFINITION", "is not a key of this file")
	if !maps.Equal(before, u.bucket()) {
		t.Error("a request with an unknown key wrote")
	}
	u.want(u.call("POST", "/api/definitions/-x", `{"keys":{"TRANSITION":"kexec"}}`), 400, "not a valid definition name")
	u.want(u.call("POST", "/api/definitions/new", `{"keys":{}}`), 400, "keys is required")
	u.want(u.call("POST", "/api/definitions/default", `{"keys":{"TRANSITION":"kexec"}}`), 400, "exists")
	u.want(u.call("PUT", "/api/definitions/default", `{"keys":{"TRANSITION":"kexec"}}`), 400, "If-Match is required")
	u.want(u.call("PUT", "/api/scripts/-x", "#!/bin/sh\n"), 400, "not a valid script name")
	u.want(u.call("PUT", "/api/scripts/x.sh", " \n"), 400, "is empty")
	u.want(u.call("PUT", "/api/scripts/x.sh", "#!/bin/sh\r\necho\r\n"), 400, "Windows line ends")
	u.want(u.call("DELETE", "/api/scripts/x.sh", ""), 400, "does not exist")
	u.want(u.call("DELETE", "/api/definitions/nope", ""), 400, "does not exist")
}

func TestUIAWSError(t *testing.T) {
	u := newUI(t)
	u.Fail = func(call string) (int, string) {
		if call == "ec2:DescribeInstances" {
			return 403, "UnauthorizedOperation"
		}
		return 0, ""
	}
	u.want(u.call("GET", "/api/instances", ""), http.StatusBadGateway, "ec2:DescribeInstances")
	u.want(u.call("GET", "/api/instances/i-1", ""), http.StatusBadGateway, "ec2:DescribeInstances")
	u.want(u.call("POST", "/api/instances/install", `{"ids":["i-1"]}`), http.StatusBadGateway, "ec2:DescribeInstances")
	u.Fail = func(call string) (int, string) { return 403, "AccessDenied" }
	u.want(u.call("GET", "/api/definitions", ""), http.StatusBadGateway, "AccessDenied", "s3:ListBucket")
}

func TestUIDefinitions(t *testing.T) {
	u := newUI(t)
	u.want(u.call("POST", "/api/definitions/db", `{"keys":{"STAGE1_IMAGE":"`+u.one+`","STAGE2_IMAGE":"`+u.two+`"}}`), 200, "db:")
	r := u.want(u.call("GET", "/api/definitions/db", ""), 200, `"ETAG"`, u.one)
	etag, _ := r.json()["ETAG"].(string)
	u.want(u.call("PUT", "/api/definitions/db", `{"keys":{"TRANSITION":"kexec"}}`, "If-Match", etag), 200, "TRANSITION")
	// The same version again: somebody else changed the file since.
	u.want(u.call("PUT", "/api/definitions/db", `{"keys":{"TRANSITION":"switchroot"}}`, "If-Match", etag), http.StatusPreconditionFailed, "somebody else changed")
	if got := u.bucket()["definitions/db/definition.env"]; !strings.Contains(got, "TRANSITION=kexec") {
		t.Errorf("the 412 wrote: %s", got)
	}
	u.want(u.call("PUT", "/api/definitions/db", `{"keys":{"TRANSITION":"switchroot"}}`, "If-Match", `"wrong"`), http.StatusPreconditionFailed)
	u.want(u.call("DELETE", "/api/definitions/db", ""), 200, "db: deleted")
}

func TestUIScripts(t *testing.T) {
	u := newUI(t)
	const v1, v2 = "#!/bin/sh\necho 1\n", "#!/bin/sh\necho 2\n"
	u.want(u.call("PUT", "/api/scripts/fix.sh", v1), 200, "written to scripts/fix.sh", "Stage 2 gets it only at the next install")
	u.want(u.call("PUT", "/api/scripts/fix.sh", v1), 200, "has this content already")
	r := u.want(u.call("GET", "/api/scripts/fix.sh", ""), 200, `"used_by":[]`, "echo 1")
	etag, _ := r.json()["etag"].(string)
	u.want(u.call("GET", "/api/scripts", ""), 200, "fix.sh")
	u.write("scripts/fix.sh", v2)
	u.want(u.call("PUT", "/api/scripts/fix.sh?yes=true", v1, "If-Match", etag), http.StatusPreconditionFailed, "somebody else changed")
	u.want(u.call("DELETE", "/api/scripts/fix.sh", ""), 200, "fix.sh: deleted")
}

func TestUICheckFindings(t *testing.T) {
	u := newUI(t)
	u.write("notes.txt", "x")
	u.write("definitions/bad/definition.env", "TRANSITION=fly\n")
	r := u.want(u.call("GET", "/api/check", ""), 200, "notes.txt", "TRANSITION")
	if r.json()["FINDINGS"] == nil {
		t.Errorf("no findings: %s", r.body)
	}
}

func TestUIReport(t *testing.T) {
	u := newUI(t)
	u.aged("instances/i-1/report", time.Now().UTC().Format(time.RFC3339)+" "+strings.Repeat("a", 40)+" stays\nline\n", time.Minute)
	u.want(u.call("GET", "/api/instances/i-1", ""), 200, `"NOW": "stage 0 stays"`, "line")
}
