//go:build !stage1

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gear2000/ec2-install-boot/test/fakeaws"
)

func newAPIReq(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:8484"
	return r
}

func openTestAccount(t *testing.T) *account {
	t.Helper()
	a, err := openAccount(context.Background(), fakeaws.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestUIEmbedded(t *testing.T) {
	data, err := uiFS.ReadFile("ui/static/index.html")
	if err != nil || !bytes.Contains(data, []byte("ec2-install-boot")) {
		t.Fatalf("embed ui: %v", err)
	}
	if _, err := uiFS.ReadFile("ui/static/app.js"); err != nil {
		t.Fatal(err)
	}
}

func TestUIAPIForeignHost(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	req := httptest.NewRequest(http.MethodGet, "/api/instances", nil)
	req.Host = "evil.example:8484"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
}

func TestUIAPIForeignOrigin(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	req := httptest.NewRequest(http.MethodPost, "/api/instances/install", strings.NewReader(`{"ids":["i-1"]}`))
	req.Host = "127.0.0.1:8484"
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
}

func TestUIAPIInstancesList(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/instances", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s", rec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) < 1 {
		t.Fatalf("instances: %v %s", err, rec.Body.String())
	}
}

func TestUIAPIInstanceShow(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/instances/i-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s", rec.Body.String())
	}
}

func TestUIAPIInstallNeedsYes(t *testing.T) {
	w := newWorld(t)
	w.ok("instance hold i-1")
	h := uiHandlerForTest(openTestAccount(t))
	body := strings.NewReader(`{"ids":["i-1"],"reboot":false,"yes":false}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodPost, "/api/instances/install", body))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	var errBody apiErr
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || !errBody.NeedYes {
		t.Fatalf("need_yes: %+v", errBody)
	}
}

func TestUIAPIInstallWithoutYesWritesNothing(t *testing.T) {
	w := newWorld(t)
	w.ok("instance hold i-1")
	before := w.bucket()
	h := uiHandlerForTest(openTestAccount(t))
	body := strings.NewReader(`{"ids":["i-1"],"reboot":false,"yes":false}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodPost, "/api/instances/install", body))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	after := w.bucket()
	if !mapsEqualBucket(before, after) {
		t.Fatal("bucket changed without yes")
	}
}

func TestUIAPIRebootRefusedInstall(t *testing.T) {
	w := newWorld(t)
	w.ok("instance install i-1")
	h := uiHandlerForTest(openTestAccount(t))
	body := strings.NewReader(`{"ids":["i-1"],"reboot":true,"yes":true}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodPost, "/api/instances/reboot", body))
	if rec.Code != http.StatusConflict {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	w.rebooted("api reboot refused")
}

func TestUIAPIDefinitions(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/definitions", nil))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
}

func TestUIAPIDefinitionSet412(t *testing.T) {
	w := newWorld(t)
	h := uiHandlerForTest(openTestAccount(t))
	show := httptest.NewRecorder()
	h.ServeHTTP(show, newAPIReq(http.MethodGet, "/api/definitions/default", nil))
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(show.Body.Bytes(), &doc)
	body := strings.NewReader(`{"keys":{"STAGE2_IMAGE":"` + w.two + `"}}`)
	req := newAPIReq(http.MethodPut, "/api/definitions/default", body)
	req.Header.Set("If-Match", `"wrong"`)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestUIAPIScripts(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/scripts", nil))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
}

func TestUIAPIScriptPut(t *testing.T) {
	_ = newWorld(t)
	h := uiHandlerForTest(openTestAccount(t))
	req := newAPIReq(http.MethodPut, "/api/scripts/demo.sh", strings.NewReader("#!/bin/sh\n"))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s", rec.Body.String())
	}
}

func TestUIAPICheck(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/check", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s", rec.Body.String())
	}
}

func TestUIAPIVersion(t *testing.T) {
	w := newWorld(t)
	_ = w
	h := uiHandlerForTest(openTestAccount(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAPIReq(http.MethodGet, "/api/version", nil))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
}

func TestUICommandInHelp(t *testing.T) {
	if !strings.Contains(usagePage(), "ui") {
		t.Fatal("usage has no ui command")
	}
}

func mapsEqualBucket(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func discardBody(r *http.Response) { _, _ = io.Copy(io.Discard, r.Body); r.Body.Close() }