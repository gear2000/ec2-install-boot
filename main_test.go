//go:build !stage1

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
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

func TestCommands(t *testing.T) {
	s := fakeS3{}
	var rebooted []string
	run := func(line string) (string, error) {
		var out strings.Builder
		open := func(context.Context, string) (account, error) {
			return account{s, func(_ context.Context, id string) error { rebooted = append(rebooted, id); return nil }}, nil
		}
		err := operate(t.Context(), open, strings.Fields(line), io.Writer(&out))
		return out.String(), err
	}
	script := filepath.Join(t.TempDir(), "rc.local")
	if err := os.WriteFile(script, []byte("echo hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EC2_INSTALL_BOOT_BUCKET", "b")
	show := func(hold, local, install, s1, s1From, s2, s2From, tr, trFrom, rc, problem, next, nextStage0 string) string {
		return "HOLD=" + hold + "\nLOCAL=" + local + "\nINSTALL=" + install + "\nSTAGE1_IMAGE=" + s1 + "\nSTAGE1_IMAGE_FROM=" + s1From +
			"\nSTAGE2_IMAGE=" + s2 + "\nSTAGE2_IMAGE_FROM=" + s2From + "\nTRANSITION=" + tr + "\nTRANSITION_FROM=" + trFrom +
			"\nRC_LOCAL=" + rc + "\nPROBLEM=" + problem + "\nNEXT_BOOT=" + next + "\nNEXT_BOOT_IN_STAGE0=" + nextStage0 + "\n"
	}
	const web, own = "definitions/web/definition.env", "instances/i-1/definition.env"
	const noGroup = "GROUP_ID=(not given: definitions/<group-id tag>/ was not read)\n"
	const elseStage0 = "boot stage 1, which then does what NEXT_BOOT says. Stage 0 stays if disk 0 has no stage 1, " +
		"and once after stage 1 could not boot stage 2"
	for _, step := range []struct{ line, want string }{
		{"definition set web --stage1-image a/b:1-stage1 --stage2-image a/b:1 --transition kexec", ""},
		{"definition set web --transition switchroot", ""}, // the other keys stay
		{"definition set default --stage2-image a/b:2", ""},
		{"definition list", "default\nweb\n"},
		{"definition set-rc-local web " + script, ""},
		{"definition show web", "STAGE1_IMAGE=a/b:1-stage1\nSTAGE2_IMAGE=a/b:1\nTRANSITION=switchroot\nRC_LOCAL=definitions/web/rc.local\n"},
		{"definition delete-rc-local web", ""},
		{"instance set i-1 --definition web --transition kexec", ""},
		{"instance show i-1", noGroup + show("no", "no", "no", "a/b:1-stage1", web, "a/b:1", web, "kexec", own, "", "",
			"stage 1 boots stage 2 by kexec", elseStage0)},
		{"instance set i-1 --transition= --stage2-image c/d:3", ""}, // an empty value removes the key
		{"instance install i-1", ""},
		{"instance show i-1", noGroup + show("no", "no", "yes", "a/b:1-stage1", web, "c/d:3", own, "switchroot", web, "", "",
			"stage 1 hands over to stage 0, which installs a/b:1-stage1 as stage 1 and c/d:3 on disk 1, then boots stage 1, which boots stage 2 by switchroot",
			"installs a/b:1-stage1 as stage 1 and c/d:3 on disk 1, then boots stage 1, which boots stage 2 by switchroot")},
		{"instance local i-1 --reboot", ""},
		{"instance hold i-1", ""},
		{"instance show i-1", noGroup + show("yes", "yes", "yes", "", "", "", "", "", "", "", "",
			"stage 1 hands over to stage 0, which stays in memory and touches no disk (hold)", "stay in memory and touch no disk (hold)")},
		{"instance clear-hold i-1 --reboot", ""},
		{"instance clear-local i-1", ""},
		{"instance clear-install i-1", ""},
		{"instance delete i-1", ""},
		{"instance show i-1 --group-id web --bucket c", show("no", "no", "no", "a/b:1-stage1", web, "a/b:1", web, "switchroot", web, "", "",
			"stage 1 boots stage 2 by switchroot", elseStage0)},
		{"instance show i-1", noGroup + show("no", "no", "no", "", "", "a/b:2", "definitions/default/definition.env", "switchroot", "(the default)", "",
			"no STAGE1_IMAGE in instances/i-1/definition.env, definitions/default/definition.env", "stage 1 boots stage 2 by switchroot", elseStage0)},
		{"definition delete web", ""},
		{"definition list", "default\n"},
		// Deleting what does not exist succeeds, as in S3.
		{"definition delete web", ""},
		{"instance clear-install i-1", ""},
		{"instance delete i-1", ""},
		{"instance delete-rc-local i-1", ""},
		{"definition list", "default\n"},
	} {
		if got, err := run(step.line); err != nil || got != step.want {
			t.Fatalf("%s: got %q, %v", step.line, got, err)
		}
	}
	if want := []string{"i-1", "i-1"}; !slices.Equal(rebooted, want) {
		t.Errorf("rebooted %v, want %v", rebooted, want)
	}
	if _, ok := s["instances/i-1/install"]; ok {
		t.Error("clear-install left install")
	}

	before := maps.Clone(s)
	for _, line := range []string{
		"definition set web", "definition set web --stage2-image a --transition halt", "definition set web --transition reboot",
		"definition set a/b --stage2-image a", "definition set web --stage2-image UPPER/x", "definition show web",
		"definition set web --definition default", "definition set web --image a", "definition set web --stage2-image a --reboot",
		"instance set i-1 --definition web", "instance set i-1 --definition default/x", "instance set web --stage2-image a",
		"instance set i-1", "instance set i-1 --transition halt", "instance set i-1 --image a",
		"instance install", "instance start i-1", "instance cancel i-1", "instance hold", "instance local web",
		"instance clear-hold i-1 i-2", "instance show i-1 --reboot",
	} {
		if _, err := run(line); err == nil {
			t.Errorf("%s: no error", line)
		}
	}
	if !maps.Equal(s, before) {
		t.Errorf("a refused command wrote to S3: %v", s)
	}
	// A broken file is not overwritten by set: the operator fixes or deletes it.
	s[own] = "TRANSITION=reboot"
	if _, err := run("instance set i-1 --transition kexec"); err == nil || s[own] != "TRANSITION=reboot" {
		t.Errorf("set over a broken file: %v, %q", err, s[own])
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
