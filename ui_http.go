//go:build !stage1

package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
)

//go:embed ui/static/*
var uiFS embed.FS

func runUI(ctx context.Context, c *call) error {
	listen := c.listen
	if listen == "" {
		listen = "127.0.0.1:8484"
	}
	if len(c.args) > 0 {
		return fmt.Errorf("unknown argument %q", c.args[0])
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	if host != "127.0.0.1" && host != "localhost" {
		return fmt.Errorf("--listen must be 127.0.0.1 or localhost, not %s", host)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	listen = host + ":" + port

	mux := http.NewServeMux()
	srv := &uiServer{account: c.account}
	srv.routes(mux)
	static, err := fs.Sub(uiFS, "ui/static")
	if err != nil {
		return err
	}
	mux.Handle("/", http.FileServer(http.FS(static)))

	cors := http.NewCrossOriginProtection()
	cors.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIFail(w, http.StatusForbidden, errors.New("cross-origin request refused"), "", false)
	}))
	handler := cors.Handler(srv.wrapHost(mux))

	url := "http://" + listen + "/"
	log.Printf("the UI: %s  bucket %s", url, c.name)
	log.Printf("Press Ctrl+C to stop.")
	return http.ListenAndServe(listen, handler)
}

type uiServer struct {
	account *account
}

func (s *uiServer) ctx(r *http.Request) context.Context {
	return r.Context()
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

func (s *uiServer) wrapHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h, _, err := net.SplitHostPort(r.Host)
			if err != nil {
				h = r.Host
			}
			if h != "127.0.0.1" && h != "localhost" {
				writeAPIFail(w, http.StatusForbidden, errors.New("Host must be localhost or 127.0.0.1"), "", false)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *uiServer) handleBucket(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, map[string]string{
		"name":   s.account.name,
		"region": s.account.ec2.Options().Region,
	})
}

func (s *uiServer) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, map[string]string{"commit": version})
}

func (s *uiServer) handleCheck(w http.ResponseWriter, r *http.Request) {
	data, out, err := jsonCheckAPI(s.ctx(r), s.account)
	if err != nil && len(data) == 0 {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(data) > 0 {
		_, _ = w.Write(data)
		return
	}
	_, _ = w.Write([]byte("{}"))
}

func (s *uiServer) handleInstanceList(w http.ResponseWriter, r *http.Request) {
	data, out, err := jsonCommand(s.ctx(r), s.account, instanceList, func(c *call) {
		c.definition = r.URL.Query().Get("definition")
	})
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *uiServer) handleInstanceShow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID.MatchString(id) {
		writeAPIFail(w, http.StatusBadRequest, fmt.Errorf("%q is not a valid instance id", id), "", false)
		return
	}
	data, out, err := jsonCommand(s.ctx(r), s.account, instanceShow, func(c *call) { c.args = []string{id} })
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *uiServer) handleInstanceAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	var body instanceBody
	if err := decodeBody(r, 1<<20, &body); err != nil {
		writeAPIFail(w, http.StatusBadRequest, err, "", false)
		return
	}
	out, err := runInstanceVerb(s.ctx(r), s.account, action, body)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		if needYes && body.Yes {
			needYes = false
		}
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleInstanceSet(w http.ResponseWriter, r *http.Request) {
	var body instanceSetBody
	if err := decodeBody(r, 1<<20, &body); err != nil {
		writeAPIFail(w, http.StatusBadRequest, err, "", false)
		return
	}
	out, err := runInstanceSet(s.ctx(r), s.account, body)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleDefinitionList(w http.ResponseWriter, r *http.Request) {
	data, out, err := jsonCommand(s.ctx(r), s.account, definitionList, nil)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *uiServer) handleDefinitionShow(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	data, out, err := definitionShowJSON(s.ctx(r), s.account, name)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	ids, _ := machinesUsingDefinition(s.ctx(r), s.account, name)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(ids) > 0 {
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) == nil {
			b, _ := json.Marshal(ids)
			m["INSTANCE_IDS"] = b
			data, _ = json.Marshal(m)
		}
	}
	_, _ = w.Write(data)
}

func (s *uiServer) handleDefinitionCreate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body definitionWriteBody
	if err := decodeBody(r, 1<<20, &body); err != nil {
		writeAPIFail(w, http.StatusBadRequest, err, "", false)
		return
	}
	out, err := runDefinitionCreate(s.ctx(r), s.account, name, body)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleDefinitionSet(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body definitionWriteBody
	if err := decodeBody(r, 1<<20, &body); err != nil {
		writeAPIFail(w, http.StatusBadRequest, err, "", false)
		return
	}
	out, err := runDefinitionSet(s.ctx(r), s.account, name, r.Header.Get("If-Match"), body)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleDefinitionDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	out, err := commandRun(s.ctx(r), s.account, definitionDelete, func(c *call) { c.args = []string{name} })
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleScriptList(w http.ResponseWriter, r *http.Request) {
	data, out, err := jsonCommand(s.ctx(r), s.account, scriptList, nil)
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *uiServer) handleScriptShow(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	text, etag, err := scriptShowMeta(s.ctx(r), s.account, name)
	if err != nil {
		status, needYes := classifyAPI(err, "")
		writeAPIFail(w, status, err, "", needYes)
		return
	}
	users, broken, _ := s.account.scriptUsers(s.ctx(r), name)
	resp := map[string]any{"name": name, "body": text, "etag": etag, "used_by": users}
	if broken != nil {
		resp["broken"] = broken.Error()
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

func (s *uiServer) handleScriptPut(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body.Close()
	if err != nil {
		writeAPIFail(w, http.StatusBadRequest, err, "", false)
		return
	}
	yes := r.URL.Query().Get("yes") == "true"
	ifMatch := r.Header.Get("If-Match")
	if ifMatch != "" {
		old, rerr := s.account.read(s.ctx(r), scriptFile(name))
		if rerr != nil {
			status, needYes := classifyAPI(rerr, "")
			writeAPIFail(w, status, rerr, "", needYes)
			return
		}
		if err := checkEtag(scriptFile(name), old.etag, ifMatch); err != nil {
			writeAPIFail(w, http.StatusPreconditionFailed, err, "", false)
			return
		}
	}
	out, err := commandRun(s.ctx(r), s.account, func(ctx context.Context, c *call) error {
		return scriptUploadFromAPI(ctx, c, name, data)
	}, func(c *call) { c.yes = yes })
	if err != nil {
		status, needYes := classifyAPI(err, out)
		if needYes && yes {
			needYes = false
		}
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func (s *uiServer) handleScriptDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	out, err := commandRun(s.ctx(r), s.account, scriptDelete, func(c *call) { c.args = []string{name} })
	if err != nil {
		status, needYes := classifyAPI(err, out)
		writeAPIFail(w, status, err, out, needYes)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiWrite{Output: out})
}

func uiHandlerForTest(a *account) http.Handler {
	cors := http.NewCrossOriginProtection()
	cors.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIFail(w, http.StatusForbidden, errors.New("cross-origin request refused"), "", false)
	}))
	mux := http.NewServeMux()
	(&uiServer{account: a}).routes(mux)
	return cors.Handler((&uiServer{account: a}).wrapHost(mux))
}