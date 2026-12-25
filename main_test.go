package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

type fakeS3 map[string]string

func (f fakeS3) get(_ context.Context, key string) ([]byte, bool, error) {
	if f[key] == "S3 IS DOWN" {
		return nil, false, errors.New("S3 is down")
	}
	v, ok := f[key]
	return []byte(v), ok, nil
}
func (f fakeS3) put(_ context.Context, key string, data []byte) error {
	f[key] = string(data)
	return nil
}
func (f fakeS3) delete(_ context.Context, key string) error {
	delete(f, key)
	return nil
}
func (f fakeS3) list(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for k := range f {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

func TestParseDefinition(t *testing.T) {
	var warnings strings.Builder
	log.SetOutput(&warnings)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(os.Stderr); log.SetFlags(log.LstdFlags) })
	d, err := parseDefinition("f", []byte("# comment\r\n\n IMAGE=repo/a:1=$(rm x)\r\nTRANSITION=reboot\nTRANSISTION=kexec\nexport A=b"))
	if want := (definition{Image: "repo/a:1=$(rm x)", Transition: "reboot"}); err != nil || d != want {
		t.Errorf("got %+v, %v", d, err)
	}
	if d, err := parseDefinition("f", []byte("TRANSITION=switchroot")); err != nil || d.Transition != "switchroot" {
		t.Errorf("switchroot: got %+v, %v", d, err)
	}
	if want := "warning: f line 5: the unknown key \"TRANSISTION\" is ignored\nwarning: f line 6: the unknown key \"export A\" is ignored\n"; warnings.String() != want {
		t.Errorf("warnings: %q", warnings.String())
	}
	for _, bad := range []string{"IMAGE", "TRANSITION=halt"} {
		if _, err := parseDefinition("f", []byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestResolve(t *testing.T) {
	const own, install = "instances/i-1/definition.env", "instances/i-1/install"
	base := fakeS3{
		"definitions/default/definition.env": "IMAGE=default",
		"definitions/default/rc.local":       "",
		"definitions/web/definition.env":     "IMAGE=web\nTRANSITION=reboot",
		"definitions/web/rc.local":           "",
		"definitions/db/definition.env":      "IMAGE=db",
	}
	tests := []struct {
		name, group string
		extra       fakeS3
		image, tr   string
		source, rc  string
		problem     string
	}{
		{"own image wins over DEFINITION", "web", fakeS3{own: "IMAGE=own\nDEFINITION=db"}, "own", "kexec", own, "definitions/default/rc.local", ""},
		{"DEFINITION wins over the group", "web", fakeS3{own: "DEFINITION=db"}, "db", "kexec", "definitions/db/definition.env", "definitions/default/rc.local", ""},
		{"group wins over default", "web", nil, "web", "reboot", "definitions/web/definition.env", "definitions/web/rc.local", ""},
		{"TRANSITION is not mixed in from another file", "web", fakeS3{own: "IMAGE=own"}, "own", "kexec", own, "definitions/web/rc.local", ""},
		{"no group", "", nil, "default", "kexec", "definitions/default/definition.env", "definitions/default/rc.local", ""},
		{"group without a folder", "nope", nil, "default", "kexec", "definitions/default/definition.env", "definitions/default/rc.local", ""},
		{"own rc.local wins", "web", fakeS3{"instances/i-1/rc.local": ""}, "web", "reboot", "definitions/web/definition.env", "instances/i-1/rc.local", ""},
		{"DEFINITION without a folder does not fall back", "web", fakeS3{own: "DEFINITION=nope"}, "", "", "", "definitions/default/rc.local", "nope"},
		{"TRANSITION alone wins over that of the group", "web", fakeS3{own: "TRANSITION=kexec"}, "web", "kexec", "definitions/web/definition.env", "definitions/web/rc.local", ""},
		{"TRANSITION alone wins over that of the default", "", fakeS3{own: "TRANSITION=reboot"}, "default", "reboot", "definitions/default/definition.env", "definitions/default/rc.local", ""},
		{"TRANSITION beside DEFINITION wins over that of the definition", "web", fakeS3{own: "DEFINITION=db\nTRANSITION=reboot"}, "db", "reboot", "definitions/db/definition.env", "definitions/default/rc.local", ""},
		{"an unknown key is ignored", "web", fakeS3{own: "DEFINITION=db\nFOO=1", "definitions/db/definition.env": "IMAGE=db\nBAR=2"}, "db", "kexec", "definitions/db/definition.env", "definitions/default/rc.local", ""},
		{"TRANSITION beside a missing DEFINITION does not fall back", "web", fakeS3{own: "DEFINITION=nope\nTRANSITION=reboot"}, "", "", "", "definitions/default/rc.local", "nope"},
		{"a definition without IMAGE does not fall back", "bad", fakeS3{"definitions/bad/definition.env": "TRANSITION=kexec"}, "", "", "", "definitions/default/rc.local", "IMAGE is missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeS3{}
			for _, m := range []fakeS3{base, tt.extra} {
				for k, v := range m {
					s[k] = v
				}
			}
			r, err := resolve(t.Context(), s, "i-1", tt.group)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(r.Problem, tt.problem) || (tt.problem == "") != (r.Problem == "") {
				t.Errorf("problem is %q, want %q", r.Problem, tt.problem)
			}
			r.Problem = ""
			if want := (resolved{Image: tt.image, Transition: tt.tr, Source: tt.source, RCLocal: tt.rc}); r != want {
				t.Errorf("got  %+v\nwant %+v", r, want)
			}
		})
	}

	r, err := resolve(t.Context(), fakeS3{install: ""}, "i-1", "")
	if err != nil || !r.Install || r.RCLocal != "" || r.Problem == "" {
		t.Errorf("only an install file: got %+v, %v", r, err)
	}
	if want := "fail and stay in the memory OS: " + r.Problem; r.next() != want {
		t.Errorf("only an install file: next boot %q", r.next())
	}

	// hold wins over everything, and nothing else is read: not even a broken definition.env.
	held := fakeS3{"instances/i-1/hold": "", install: "", "instances/i-1/local": "", "instances/i-1/rc.local": "", own: "TRANSITION=halt"}
	r, err = resolve(t.Context(), held, "i-1", "")
	if err != nil || r != (resolved{Hold: true, Local: true, Install: true}) || !strings.HasPrefix(r.next(), "stay in the memory OS and touch no disk") {
		t.Errorf("hold: got %+v, %v, next boot %q", r, err, r.next())
	}
	next := map[string]fakeS3{
		"run instances/i-1/rc.local in place of the baked script": {"instances/i-1/local": "", "instances/i-1/rc.local": ""},
		"boot the OS on disk 1 by switchroot, or stay in the memory OS if disk 1 has none (local). install is left and ignored": {
			"instances/i-1/local": "", install: "", "definitions/default/definition.env": "IMAGE=default"},
		"boot the OS on disk 1 by switchroot, or stay in the memory OS if disk 1 has none (local)": {"instances/i-1/local": ""},
		"install default on disk 1 and boot it by switchroot":                                      {install: "", own: "TRANSITION=switchroot", "definitions/default/definition.env": "IMAGE=default"},
		"boot the OS on disk 1 by switchroot, or stay in the memory OS if disk 1 has none":         {own: "TRANSITION=reboot", "definitions/default/definition.env": "IMAGE=default"},
	}
	for want, s := range next {
		if r, err := resolve(t.Context(), s, "i-1", ""); err != nil || r.next() != want {
			t.Errorf("%v: next boot %q, %v, want %q", s, r.next(), err, want)
		}
	}

	// An S3 failure must never look like a missing file: the baked script wipes a disk, and hold
	// must never turn into an install.
	for _, key := range []string{own, install, "instances/i-1/hold", "instances/i-1/local", "instances/i-1/rc.local", "definitions/default/definition.env"} {
		if _, err := resolve(t.Context(), fakeS3{key: "S3 IS DOWN"}, "i-1", ""); err == nil {
			t.Errorf("S3 is down for %s: no error", key)
		}
	}
}

func TestCommands(t *testing.T) {
	s := fakeS3{}
	run := func(line string) (string, error) {
		var out strings.Builder
		open := func(context.Context, string) (store, error) { return s, nil }
		err := operate(t.Context(), open, strings.Fields(line), io.Writer(&out))
		return out.String(), err
	}
	script := filepath.Join(t.TempDir(), "rc.local")
	if err := os.WriteFile(script, []byte("echo hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EC2_INSTALL_BOOT_BUCKET", "b")
	for _, step := range []struct{ line, want string }{
		{"definition set web --image a/b:1 --transition reboot", ""},
		{"definition set default --image a/b:2", ""},
		{"definition list", "default\nweb\n"},
		{"definition set-rc-local web " + script, ""},
		{"definition show web", "IMAGE=a/b:1\nTRANSITION=reboot\nRC_LOCAL=definitions/web/rc.local\n"},
		{"instance set i-1 --definition web --transition kexec", ""},
		{"instance show i-1", "IMAGE=a/b:1\nTRANSITION=kexec\nSOURCE=definitions/web/definition.env\nRC_LOCAL=definitions/web/rc.local\nINSTALL=none\nHOLD=no\nLOCAL=no\n" +
			"PROBLEM=\nNEXT_BOOT=run definitions/web/rc.local in place of the baked script\n"},
		{"instance set i-1 --transition switchroot", ""},
		{"instance show i-1 --group-id web", "IMAGE=a/b:1\nTRANSITION=switchroot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=definitions/web/rc.local\nINSTALL=none\nHOLD=no\nLOCAL=no\n" +
			"PROBLEM=\nNEXT_BOOT=run definitions/web/rc.local in place of the baked script\n"},
		{"instance set i-1 --definition web", ""},
		{"instance install i-1", ""},
		{"definition delete-rc-local web", ""},
		{"instance show i-1", "IMAGE=a/b:1\nTRANSITION=reboot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=\nINSTALL=pending\nHOLD=no\nLOCAL=no\n" +
			"PROBLEM=\nNEXT_BOOT=install a/b:1 on disk 1 and boot it by reboot\n"},
		{"instance local i-1", ""},
		{"instance hold i-1", ""},
		{"instance show i-1", "IMAGE=\nTRANSITION=\nSOURCE=\nRC_LOCAL=\nINSTALL=pending\nHOLD=yes\nLOCAL=yes\n" +
			"PROBLEM=\nNEXT_BOOT=stay in the memory OS and touch no disk (hold). Every other file is left as it is\n"},
		{"instance clear-hold i-1", ""},
		{"instance show i-1", "IMAGE=a/b:1\nTRANSITION=reboot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=\nINSTALL=pending\nHOLD=no\nLOCAL=yes\n" +
			"PROBLEM=\nNEXT_BOOT=boot the OS on disk 1 by switchroot, or stay in the memory OS if disk 1 has none (local). install is left and ignored\n"},
		{"instance clear-local i-1", ""},
		{"instance cancel i-1", ""},
		{"instance delete i-1", ""},
		{"instance show i-1 --group-id web --bucket c", "IMAGE=a/b:1\nTRANSITION=reboot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=\nINSTALL=none\nHOLD=no\nLOCAL=no\n" +
			"PROBLEM=\nNEXT_BOOT=boot the OS on disk 1 by switchroot, or stay in the memory OS if disk 1 has none\n"},
		{"definition delete web", ""},
		{"definition list", "default\n"},
		// Deleting what does not exist succeeds, as in S3.
		{"definition delete web", ""},
		{"instance cancel i-1", ""},
		{"instance delete i-1", ""},
		{"instance delete-rc-local i-1", ""},
		{"definition list", "default\n"},
	} {
		if got, err := run(step.line); err != nil || got != step.want {
			t.Fatalf("%s: got %q, %v", step.line, got, err)
		}
	}
	before := len(s)
	for _, line := range []string{
		"definition set web", "definition set web --image a --transition halt", "definition set a/b --image a",
		"definition show web", "definition set web --image a --definition default",
		"instance set i-1 --definition web", "instance set i-1 --definition default --image a", "instance set web --image a",
		"instance set i-1", "instance set i-1 --transition halt", "instance set i-1 --definition default --transition halt",
		"definition set web --transition reboot",
		"instance install", "instance start i-1", "instance hold", "instance local web", "instance clear-hold i-1 i-2",
		"definition set web --image a --transition switch-root",
	} {
		if _, err := run(line); err == nil {
			t.Errorf("%s: no error", line)
		}
	}
	if len(s) != before {
		t.Errorf("a refused command wrote to S3: %v", s)
	}
	t.Setenv("EC2_INSTALL_BOOT_BUCKET", "")
	if _, err := run("definition list"); err == nil {
		t.Error("no bucket: no error")
	}
}

// answer is a server that answers every request with status.
func answer(t *testing.T, status int) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(server.Close)
	return server.URL
}

// hangUp is a server that closes every connection without an answer.
func hangUp(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// metadataAt is "self" with the metadata service at url.
func metadataAt(t *testing.T, url string) error {
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", url)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	return self(t.Context(), []string{"show"}, io.Discard)
}

// closedPort is an address where nothing listens.
func closedPort(t *testing.T) string {
	server := httptest.NewServer(nil)
	server.Close()
	return server.URL
}

// The boot script tries again only after network errors, time outs and server errors.
func TestUnreachable(t *testing.T) {
	s3At := func(url string) bucket {
		cfg := aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
			BaseEndpoint: aws.String(url), RetryMaxAttempts: 1}
		return bucket{"b", s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })}
	}
	exportFrom := func(url string) error {
		return export(t.Context(), strings.TrimPrefix(url, "http://")+"/x:1", io.Discard)
	}
	images := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	registryURL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/broken/blobs/") && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("part of a layer"))
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close() // the download breaks off in the middle
			return
		}
		images.ServeHTTP(w, r)
	}))
	t.Cleanup(registryURL.Close)
	ref, err := name.ParseReference(strings.TrimPrefix(registryURL.URL, "http://") + "/ok:1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	broken, err := name.ParseReference(strings.TrimPrefix(registryURL.URL, "http://") + "/broken:1")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(broken, img); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		err  func() error
		want bool
	}{
		{"S3 answers 503", func() error { _, _, err := s3At(answer(t, 503)).get(t.Context(), "k"); return err }, true},
		{"S3 is not there", func() error { _, _, err := s3At(closedPort(t)).get(t.Context(), "k"); return err }, true},
		{"S3 answers 403", func() error { _, _, err := s3At(answer(t, 403)).get(t.Context(), "k"); return err }, false},
		{"S3 hangs up", func() error { _, _, err := s3At(hangUp(t)).get(t.Context(), "k"); return err }, true},
		{"the metadata service is not there", func() error { return metadataAt(t, closedPort(t)) }, true},
		{"the metadata service answers 503", func() error { return metadataAt(t, answer(t, 503)) }, true},
		{"the metadata service hangs up", func() error { return metadataAt(t, hangUp(t)) }, true},
		{"the registry hangs up", func() error { return exportFrom(hangUp(t)) }, true},
		{"the download of a layer breaks off", func() error { return export(t.Context(), broken.String(), io.Discard) }, true},
		{"the registry answers 503", func() error { return exportFrom(answer(t, 503)) }, true},
		{"the registry is not there", func() error { return exportFrom(closedPort(t)) }, true},
		{"the registry answers 401", func() error { return exportFrom(answer(t, 401)) }, false},
		{"the image does not exist", func() error { return exportFrom(registryURL.URL) }, false},
		{"stdout is closed", func() error {
			return export(t.Context(), ref.String(), failingWriter{})
		}, false},
		{"time out", func() error { return fmt.Errorf("x: %w", context.DeadlineExceeded) }, true},
		{"a bad image name", func() error { return export(t.Context(), "UPPER/x", io.Discard) }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.err()
			if err == nil || unreachable(err) != tt.want {
				t.Errorf("unreachable(%v) is not %v", err, tt.want)
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, &fs.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.EPIPE}
}

// A registry that stops sending data does not make export wait forever.
func TestExportStall(t *testing.T) {
	stallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stallTimeout = 2 * time.Minute })
	images := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done() // sends the headers, then nothing
			return
		}
		images.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ref, err := name.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/x:1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	err = export(t.Context(), ref.String(), io.Discard)
	if !errors.Is(err, errStalled) || !unreachable(err) {
		t.Errorf("got %v", err)
	}
}

// A private ECR registry gets a token from ECR, in the region of its host name. Others get no login.
func TestRegistryAuth(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" ||
			!strings.Contains(r.Header.Get("Authorization"), "/ap-northeast-1/ecr/") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q}]}`, base64.StdEncoding.EncodeToString([]byte("AWS:the-password")))
	}))
	t.Cleanup(api.Close)
	t.Setenv("AWS_ENDPOINT_URL_ECR", api.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "a")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "b")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	for image, want := range map[string]authn.Authenticator{
		"123456789012.dkr.ecr.ap-northeast-1.amazonaws.com/os:1":         &authn.Basic{Username: "AWS", Password: "the-password"},
		"docker.io/config0/ec2-boot-image-ubuntu":                        authn.Anonymous,
		"public.ecr.aws/x/y:1":                                           authn.Anonymous,
		"123456789012.dkr.ecr.ap-northeast-1.amazonaws.com.example/os:1": authn.Anonymous,
	} {
		ref, err := name.ParseReference(image)
		if err != nil {
			t.Fatal(err)
		}
		got, err := registryAuth(t.Context(), ref)
		if err != nil {
			t.Fatalf("%s: %v", image, err)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: got %v, want %v", image, got, want)
		}
	}
}
