//go:build !stage1

package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
)

//go:embed ui/static/*
var uiFS embed.FS

// runUI serves the UI on a loopback address until the program ends.
func runUI(_ context.Context, c *call) error {
	if len(c.args) > 0 {
		return fmt.Errorf("unknown argument %q", c.args[0])
	}
	host, port, err := net.SplitHostPort(c.listen)
	if err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	if host != "127.0.0.1" && host != "localhost" {
		return fmt.Errorf("--listen must be 127.0.0.1 or localhost, not %s", host)
	}
	if host == "localhost" {
		host = "127.0.0.1" // not ::1, which the browser may not try
	}
	handler, err := uiHandler(c.account)
	if err != nil {
		return err
	}
	log.Printf("the UI: http://%s:%s/ for the bucket %s. Press Ctrl+C to stop", host, port, c.name)
	return http.ListenAndServe(net.JoinHostPort(host, port), handler)
}

// uiHandler is the whole UI: the API under /api and the pages. A page of another website cannot call it, and
// a name other than localhost cannot reach it, so a DNS name that points here is of no use either.
func uiHandler(a *account) (http.Handler, error) {
	static, err := fs.Sub(uiFS, "ui/static")
	if err != nil {
		return nil, err
	}
	s := &uiServer{account: a}
	mux := http.NewServeMux()
	s.routes(mux)
	mux.Handle("/", http.FileServer(http.FS(static)))

	cross := http.NewCrossOriginProtection()
	cross.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIStatus(w, http.StatusForbidden, errors.New("a request from another website is refused"))
	}))
	return noFraming(cross.Handler(onlyLocalhost(mux))), nil
}

// noFraming keeps another page from showing the UI in a frame.
func noFraming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func onlyLocalhost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "127.0.0.1" && host != "localhost" {
			writeAPIStatus(w, http.StatusForbidden, errors.New("the Host must be localhost or 127.0.0.1"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type uiServer struct {
	account *account
}

func (s *uiServer) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bucket", s.handleBucket)
	mux.HandleFunc("GET /api/version", s.handleVersion)
	mux.HandleFunc("GET /api/check", s.handleCheck)
	mux.HandleFunc("GET /api/instances", s.handleInstanceList)
	mux.HandleFunc("GET /api/instances/{id}", s.handleInstanceShow)
	mux.HandleFunc("POST /api/instances/{action}", s.handleInstanceAction)
	mux.HandleFunc("PUT /api/instances", s.handleInstanceSet)
	mux.HandleFunc("GET /api/definitions", s.handleDefinitionList)
	mux.HandleFunc("GET /api/definitions/{name}", s.handleDefinitionShow)
	mux.HandleFunc("POST /api/definitions/{name}", s.handleDefinitionCreate)
	mux.HandleFunc("PUT /api/definitions/{name}", s.handleDefinitionSet)
	mux.HandleFunc("DELETE /api/definitions/{name}", s.handleDefinitionDelete)
	mux.HandleFunc("GET /api/scripts", s.handleScriptList)
	mux.HandleFunc("GET /api/scripts/{name}", s.handleScriptShow)
	mux.HandleFunc("PUT /api/scripts/{name}", s.handleScriptPut)
	mux.HandleFunc("DELETE /api/scripts/{name}", s.handleScriptDelete)
}

// readJSON answers with the JSON of a command that only reads.
func (s *uiServer) readJSON(w http.ResponseWriter, r *http.Request, fn func(context.Context, *call) error, setup func(*call)) {
	data, err := jsonCommand(r.Context(), s.account.fresh(), fn, setup)
	if err != nil {
		writeAPIFail(w, err, "")
		return
	}
	writeRaw(w, data)
}

func writeRaw(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}

// writeCommand runs a command that writes, and answers with the lines it prints.
func (s *uiServer) writeCommand(w http.ResponseWriter, r *http.Request, fn func(context.Context, *call) error, setup func(*call)) {
	out, err := commandRun(r.Context(), s.account.fresh(), fn, setup)
	s.answerWrite(w, out, err)
}

func (s *uiServer) answerWrite(w http.ResponseWriter, out string, err error) {
	if err != nil {
		writeAPIFail(w, err, out)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleBucket(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, map[string]string{"name": s.account.name, "region": s.account.ec2.Options().Region})
}

func (s *uiServer) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, map[string]string{"commit": version})
}

// handleCheck answers with the findings. The command ends with an error when there is one of level ERROR, but
// the findings are what the page shows.
func (s *uiServer) handleCheck(w http.ResponseWriter, r *http.Request) {
	data, err := jsonCommand(r.Context(), s.account.fresh(), check, nil)
	if err != nil && len(data) == 0 {
		writeAPIFail(w, err, "")
		return
	}
	writeRaw(w, data)
}

func (s *uiServer) handleInstanceList(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, instanceList, func(c *call) { c.definition = r.URL.Query().Get("definition") })
}

func (s *uiServer) handleInstanceShow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := validIDs([]string{id}); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	s.readJSON(w, r, instanceShow, func(c *call) { c.args = []string{id} })
}

func (s *uiServer) handleInstanceAction(w http.ResponseWriter, r *http.Request) {
	var body instanceBody
	if err := decodeBody(r, &body); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	out, err := runInstanceVerb(r.Context(), s.account.fresh(), r.PathValue("action"), body)
	s.answerWrite(w, out, err)
}

func (s *uiServer) handleInstanceSet(w http.ResponseWriter, r *http.Request) {
	var body instanceSetBody
	if err := decodeBody(r, &body); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	out, err := runInstanceSet(r.Context(), s.account.fresh(), body)
	s.answerWrite(w, out, err)
}

func (s *uiServer) handleDefinitionList(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, definitionList, nil)
}

func (s *uiServer) handleDefinitionShow(w http.ResponseWriter, r *http.Request) {
	doc, err := definitionDoc(r.Context(), s.account.fresh(), r.PathValue("name"))
	if err != nil {
		writeAPIFail(w, err, "")
		return
	}
	writeAPIJSON(w, http.StatusOK, doc)
}

func (s *uiServer) handleDefinitionCreate(w http.ResponseWriter, r *http.Request) {
	var body definitionWriteBody
	if err := decodeBody(r, &body); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	out, err := runDefinitionWrite(r.Context(), s.account.fresh(), definitionCreate, r.PathValue("name"), body)
	s.answerWrite(w, out, err)
}

// handleDefinitionSet writes only over the version that the caller read: its If-Match.
func (s *uiServer) handleDefinitionSet(w http.ResponseWriter, r *http.Request) {
	var body definitionWriteBody
	if err := decodeBody(r, &body); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	a, name := s.account.fresh(), r.PathValue("name")
	if err := validDefinition(name); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	want := r.Header.Get("If-Match")
	if want == "" {
		writeAPIFail(w, errors.New("If-Match is required"), "")
		return
	}
	if err := a.matches(r.Context(), definitionFile(name), want); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	out, err := runDefinitionWrite(r.Context(), a, definitionSet, name, body)
	s.answerWrite(w, out, err)
}

func (s *uiServer) handleDefinitionDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := validDefinition(name); err != nil {
		writeAPIFail(w, err, "")
		return
	}
	s.writeCommand(w, r, definitionDelete, func(c *call) { c.args = []string{name} })
}

func (s *uiServer) handleScriptList(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, scriptList, nil)
}

func (s *uiServer) handleScriptShow(w http.ResponseWriter, r *http.Request) {
	a, name := s.account.fresh(), r.PathValue("name")
	obj, err := readScript(r.Context(), a, name)
	if err != nil {
		writeAPIFail(w, err, "")
		return
	}
	users, broken, err := a.scriptUsers(r.Context(), name)
	if err != nil {
		writeAPIFail(w, err, "")
		return
	}
	resp := map[string]any{"name": name, "body": string(obj.data), "etag": obj.etag, "used_by": append([]string{}, users...)}
	if broken != nil {
		resp["broken"] = broken.Error()
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

// handleScriptPut takes the script as the body. With If-Match it writes only over the version that the
// caller read. ?yes=true replaces a script that has other content.
func (s *uiServer) handleScriptPut(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeAPIFail(w, fmt.Errorf("read body: %w", err), "")
		return
	}
	a, name := s.account.fresh(), r.PathValue("name")
	if !validName.MatchString(name) {
		writeAPIFail(w, fmt.Errorf("%q is not a valid script name", name), "")
		return
	}
	if want := r.Header.Get("If-Match"); want != "" {
		if err := a.matches(r.Context(), scriptFile(name), want); err != nil {
			writeAPIFail(w, err, "")
			return
		}
	}
	out, err := commandRun(r.Context(), a, func(ctx context.Context, c *call) error {
		return scriptUpload(ctx, c, name, data, "the script")
	}, func(c *call) {
		c.yes = r.URL.Query().Get("yes") == "true"
		c.typed = "ec2-install-boot script set " + name + " FILE"
	})
	s.answerWrite(w, out, err)
}

func (s *uiServer) handleScriptDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validName.MatchString(name) {
		writeAPIFail(w, fmt.Errorf("%q is not a valid script name", name), "")
		return
	}
	s.writeCommand(w, r, scriptDelete, func(c *call) { c.args = []string{name} })
}
