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
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

// serve runs a handler for one test and returns its address without http://.
func serve(t *testing.T, h http.HandlerFunc) string {
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// always is a server that answers every request with status.
func always(t *testing.T, status int) string {
	return serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
}

// hangUp is a server that closes every connection without an answer.
func hangUp(t *testing.T) string {
	return serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	})
}

// closedPort is an address where nothing listens.
func closedPort(t *testing.T) string {
	server := httptest.NewServer(nil)
	server.Close()
	return strings.TrimPrefix(server.URL, "http://")
}

// push puts a small image into the registry at host and returns its name. Its layer is larger than the buffers of a download.
func push(t *testing.T, image string) string {
	ref, err := name.ParseReference(image)
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	return image
}

func newRegistry() http.Handler { return registry.New(registry.Logger(log.New(io.Discard, "", 0))) }

// metadataAt is "self show" with the metadata service at host.
func metadataAt(t *testing.T, host string) error {
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", "http://"+host)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	return run([]string{"self", "show"}, io.Discard)
}

// The boot script tries again only after network errors, time outs, server errors and a pull limit.
func TestUnreachable(t *testing.T) {
	s3At := func(host string) error {
		cfg := aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
			BaseEndpoint: aws.String("http://" + host), RetryMaxAttempts: 1}
		_, _, err := bucket{"b", s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })}.get(t.Context(), "k")
		return err
	}
	exportFrom := func(host string) error { return export(t.Context(), host+"/x:1", io.Discard) }
	images := newRegistry()
	host := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/broken/blobs/") && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("part of a layer"))
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close() // the download breaks off in the middle
			return
		}
		images.ServeHTTP(w, r)
	})
	ok, broken := push(t, host+"/ok:1"), push(t, host+"/broken:1")

	for _, tt := range []struct {
		name string
		err  func() error
		want bool
	}{
		{"S3 answers 503", func() error { return s3At(always(t, 503)) }, true},
		{"S3 is not there", func() error { return s3At(closedPort(t)) }, true},
		{"S3 answers 403", func() error { return s3At(always(t, 403)) }, false},
		{"S3 hangs up", func() error { return s3At(hangUp(t)) }, true},
		{"the metadata service is not there", func() error { return metadataAt(t, closedPort(t)) }, true},
		{"the metadata service answers 503", func() error { return metadataAt(t, always(t, 503)) }, true},
		{"the metadata service hangs up", func() error { return metadataAt(t, hangUp(t)) }, true},
		{"the registry hangs up", func() error { return exportFrom(hangUp(t)) }, true},
		{"the download of a layer breaks off", func() error { return export(t.Context(), broken, io.Discard) }, true},
		{"the registry answers 503", func() error { return exportFrom(always(t, 503)) }, true},
		{"the pull limit is used up", func() error { return exportFrom(always(t, 429)) }, true},
		{"the pull limit is used up at the lookup", func() error { return lookup(t.Context(), always(t, 429)+"/x:1") }, true},
		{"the registry is not there", func() error { return exportFrom(closedPort(t)) }, true},
		{"the registry answers 401", func() error { return exportFrom(always(t, 401)) }, false},
		{"the image does not exist", func() error { return exportFrom(host) }, false},
		{"the lookup of an image that does not exist", func() error { return lookup(t.Context(), host+"/x:1") }, false},
		{"stdout is closed", func() error { return export(t.Context(), ok, failingWriter{}) }, false},
		{"time out", func() error { return fmt.Errorf("x: %w", context.DeadlineExceeded) }, true},
		{"a bad image name", func() error { return export(t.Context(), "UPPER/x", io.Discard) }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(tt.name, "metadata") { // those set the environment
				t.Parallel()
			}
			err := tt.err()
			if err == nil || unreachable(err) != tt.want {
				t.Errorf("unreachable(%v) is not %v", err, tt.want)
			}
			// Only then the exit status is 75.
			if errors.As(retryable(err), new(unreachableError)) != tt.want {
				t.Errorf("retryable(%v) is not %v", err, tt.want)
			}
		})
	}
	if err := lookup(t.Context(), ok); err != nil {
		t.Errorf("an image that is there: %v", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, &fs.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.EPIPE}
}

// What the operator is told about an image: a refusal only when the instance would be refused too.
func TestJudge(t *testing.T) {
	images := newRegistry()
	host := serve(t, images.ServeHTTP)
	for _, tt := range []struct {
		name, image        string
		missing, unchecked bool
	}{
		{"an image that is there", push(t, host+"/ok:1"), false, false},
		{"no such tag", host + "/ok:2", true, false},
		{"no login, or no such repository", always(t, 401) + "/x:1", true, false},
		{"forbidden", always(t, 403) + "/x:1", true, false},
		{"a name in quotes", `"docker.io/a/b:1"`, true, false},
		{"the registry answers 503", always(t, 503) + "/x:1", false, true},
		{"the pull limit is used up", always(t, 429) + "/x:1", false, true},
		{"the registry is not there", closedPort(t) + "/x:1", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if v := judge(t.Context(), tt.image); (v.missing != "") != tt.missing || (v.unchecked != "") != tt.unchecked {
				t.Errorf("got %+v", v)
			}
		})
	}
}

// A registry that sends no data does not make export wait forever, and nothing is written: stage 0 wipes
// disk 1 at the first bytes.
func TestExportStall(t *testing.T) {
	stallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stallTimeout = 2 * time.Minute })
	images := newRegistry()
	host := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done() // sends the headers, then nothing
			return
		}
		images.ServeHTTP(w, r)
	})
	var out strings.Builder
	err := export(t.Context(), push(t, host+"/x:1"), &out)
	if !errors.Is(err, errStalled) || !unreachable(err) {
		t.Errorf("got %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("wrote %d bytes, and the registry sent none", out.Len())
	}
}

// The time in which nobody takes the data is no stall of the registry: stage 0 formats disk 1 at the first bytes.
func TestExportSlowDisk(t *testing.T) {
	stallTimeout = time.Second
	t.Cleanup(func() { stallTimeout = 2 * time.Minute })
	host := serve(t, newRegistry().ServeHTTP)
	if err := export(t.Context(), push(t, host+"/x:1"), &slowDisk{}); err != nil {
		t.Errorf("got %v", err)
	}
}

// slowDisk takes its first data only after twice the time that a stall may last.
type slowDisk struct{ ready bool }

func (d *slowDisk) Write(p []byte) (int, error) {
	if !d.ready {
		time.Sleep(2 * stallTimeout)
		d.ready = true
	}
	return len(p), nil
}

// A private ECR registry gets a token from ECR, in the region of its host name. Others get no login.
func TestRegistryAuth(t *testing.T) {
	const private = "123456789012.dkr.ecr.ap-northeast-1.amazonaws.com/os:1"
	allowed := true
	api := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if !allowed || r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" ||
			!strings.Contains(r.Header.Get("Authorization"), "/ap-northeast-1/ecr/") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q}]}`, base64.StdEncoding.EncodeToString([]byte("AWS:the-password")))
	})
	t.Setenv("AWS_ENDPOINT_URL_ECR", "http://"+api)
	t.Setenv("AWS_ACCESS_KEY_ID", "a")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "b")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	for image, want := range map[string]authn.Authenticator{
		private: &authn.Basic{Username: "AWS", Password: "the-password"},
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
	// The operator has no right to ECR. The role of the instance may have it, so this is no refusal.
	allowed = false
	if v := judge(t.Context(), private); v.missing != "" || v.unchecked == "" {
		t.Errorf("ECR refuses the operator: got %+v", v)
	}
}
