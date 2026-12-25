// fake is the metadata service, S3 and an OCI registry for the QEMU test, on one port per instance.
//
// usage: fake S3_DIR TARGET.tar NOKERNEL.tar
//
// Port 9000+N is the network of the instance i-N. The bucket my-bucket is the directory S3_DIR.
// While S3_DIR/instances/i-N/S3-IS-DOWN exists, S3 answers i-N with 503.
// The registry has the image of TARGET.tar as "target", that of NOKERNEL.tar as "nokernel", and
// an image without files as "empty".
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

const instances = 20

func main() {
	dir := os.Args[1]
	images := registry.New(registry.Logger(log.New(os.Stderr, "registry: ", 0)))
	for n := 1; n <= instances; n++ {
		mux := http.NewServeMux()
		mux.Handle("/v2/", images)
		mux.Handle("/latest/", metadata(fmt.Sprintf("i-%d", n)))
		mux.Handle("/my-bucket/", http.StripPrefix("/my-bucket/", bucket(dir, fmt.Sprintf("i-%d", n))))
		go func() { log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", 9000+n), mux)) }()
	}
	repos := map[string]v1.Image{"empty": empty.Image}
	for i, repo := range []string{"target", "nokernel"} {
		img, err := tarball.ImageFromPath(os.Args[2+i], nil)
		if err != nil {
			log.Fatal(err)
		}
		repos[repo] = img
	}
	for repo, img := range repos {
		ref, err := name.ParseReference("localhost:9001/" + repo)
		if err != nil {
			log.Fatal(err)
		}
		for try := 0; ; try++ { // the first request can come before the port is open
			if err = remote.Write(ref, img); err == nil {
				break
			}
			if try == 20 {
				log.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	fmt.Println("ready")
	select {}
}

// metadata answers IMDSv2 only: a request without the token is refused.
func metadata(id string) http.HandlerFunc {
	files := map[string]string{
		"/latest/meta-data/instance-id":                             id,
		"/latest/meta-data/tags/instance/ec2-install-boot-bucket":   "my-bucket",
		"/latest/meta-data/tags/instance/ec2-install-boot-group-id": "web",
		"/latest/meta-data/iam/security-credentials/":               "role",
		"/latest/meta-data/iam/security-credentials/role":           `{"Code":"Success","Type":"AWS-HMAC","AccessKeyId":"AKIDFROMROLE","SecretAccessKey":"s","Token":"t","LastUpdated":"2026-01-01T00:00:00Z","Expiration":"2099-01-01T00:00:00Z"}`,
		"/latest/dynamic/instance-identity/document":                `{"region":"eu-west-1"}`,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			fmt.Fprint(w, "the-token")
			return
		}
		if r.Header.Get("X-Aws-Ec2-Metadata-Token") != "the-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}
}

// bucket has the two S3 calls the boot script makes. The credentials must be those of the role.
func bucket(dir, id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := filepath.Join(dir, filepath.Clean("/"+r.URL.Path))
		log.Print(r.Method, " ", r.URL.Path)
		if _, err := os.Stat(filepath.Join(dir, "instances", id, "S3-IS-DOWN")); err == nil {
			fail(w, http.StatusServiceUnavailable, "ServiceUnavailable")
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=AKIDFROMROLE/") ||
			!strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/s3/") {
			fail(w, http.StatusForbidden, "AccessDenied")
			return
		}
		switch r.Method {
		case http.MethodGet:
			data, err := os.ReadFile(key)
			if errors.Is(err, fs.ErrNotExist) {
				fail(w, http.StatusNotFound, "NoSuchKey")
				return
			}
			if err != nil {
				log.Fatal(err)
			}
			w.Write(data)
		case http.MethodDelete:
			if err := os.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Fatal(err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			fail(w, http.StatusNotImplemented, "NotImplemented")
		}
	}
}

func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
}
