// fake is the metadata service, S3 and an OCI registry for the QEMU test, on one port per instance.
//
// usage: fake S3_DIR IMAGE_DIR
//
// Port 9000+N is the network of the instance i-N. The bucket my-bucket is the directory S3_DIR.
// While S3_DIR/instances/i-N/S3-IS-DOWN exists, S3 answers i-N with 503. While
// S3_DIR/instances/i-N/SLOW exists, the registry sends i-N about 1 MB a second.
// The registry has each IMAGE_DIR/<name>.tar (from docker save) as <name>, an image without files
// as "empty", and "big": the image "nokernel" with a layer of 3 GB of random data more. That
// layer is made while it is sent, so it is never in RAM or on disk.
package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const instances = 30

func main() {
	dir := os.Args[1]
	big, err := newBigLayer(3, 1<<30)
	if err != nil {
		log.Fatal(err)
	}
	blobs := blobHandler{registry.NewInMemoryBlobHandler(), big}
	images := registry.New(registry.Logger(log.New(os.Stderr, "registry: ", 0)), registry.WithBlobHandler(blobs))
	for n := 1; n <= instances; n++ {
		id := fmt.Sprintf("i-%d", n)
		slow := filepath.Join(dir, "instances", id, "SLOW")
		mux := http.NewServeMux()
		mux.Handle("/v2/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := os.Stat(slow); err == nil && strings.Contains(r.URL.Path, "/blobs/") {
				w = slowWriter{w}
			}
			images.ServeHTTP(w, r)
		}))
		mux.Handle("/latest/", metadata(id))
		mux.Handle("/my-bucket/", http.StripPrefix("/my-bucket/", bucket(dir, id)))
		go func() { log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", 9000+n), mux)) }()
	}
	repos := map[string]v1.Image{"empty": empty.Image}
	tars, err := filepath.Glob(filepath.Join(os.Args[2], "*.tar"))
	if err != nil {
		log.Fatal(err)
	}
	for _, path := range tars {
		img, err := tarball.ImageFromPath(path, nil)
		if err != nil {
			log.Fatal(err)
		}
		repos[strings.TrimSuffix(filepath.Base(path), ".tar")] = img
	}
	if repos["big"], err = mutate.AppendLayers(repos["nokernel"], big); err != nil {
		log.Fatal(err)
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

// slowWriter sends about 1 MB a second.
type slowWriter struct{ http.ResponseWriter }

func (w slowWriter) Write(p []byte) (int, error) {
	sent := 0
	for len(p) > 0 {
		n, err := w.ResponseWriter.Write(p[:min(len(p), 16<<10)])
		sent += n
		if err != nil {
			return sent, err
		}
		p = p[n:]
		time.Sleep(16 * time.Millisecond)
	}
	return sent, nil
}

// bigLayer is an uncompressed tar of files of random data, the same each time it is made.
type bigLayer struct {
	files, size int64
	digest      v1.Hash
	length      int64
}

func newBigLayer(files, size int64) (*bigLayer, error) {
	l := &bigLayer{files: files, size: size}
	h := sha256.New()
	n, err := io.Copy(h, l.stream())
	if err != nil {
		return nil, err
	}
	l.length = n
	l.digest = v1.Hash{Algorithm: "sha256", Hex: fmt.Sprintf("%x", h.Sum(nil))}
	return l, nil
}

func (l *bigLayer) stream() io.ReadCloser {
	r, w := io.Pipe()
	go func() {
		t := tar.NewWriter(w)
		err := t.WriteHeader(&tar.Header{Name: "big/", Typeflag: tar.TypeDir, Mode: 0o755})
		for i := int64(0); i < l.files && err == nil; i++ {
			if err = t.WriteHeader(&tar.Header{Name: fmt.Sprintf("big/%d", i), Size: l.size, Mode: 0o644}); err == nil {
				_, err = io.CopyN(t, rand.NewChaCha8([32]byte{byte(i)}), l.size)
			}
		}
		if err == nil {
			err = t.Close()
		}
		w.CloseWithError(err)
	}()
	return r
}

func (l *bigLayer) Digest() (v1.Hash, error)                { return l.digest, nil }
func (l *bigLayer) DiffID() (v1.Hash, error)                { return l.digest, nil }
func (l *bigLayer) Compressed() (io.ReadCloser, error)      { return l.stream(), nil }
func (l *bigLayer) Uncompressed() (io.ReadCloser, error)    { return l.stream(), nil }
func (l *bigLayer) Size() (int64, error)                    { return l.length, nil }
func (l *bigLayer) MediaType() (types.MediaType, error)     { return types.OCIUncompressedLayer, nil }

// blobHandler keeps blobs in memory, except the big layer, which it makes when it is read.
type blobHandler struct {
	mem registry.BlobHandler
	big *bigLayer
}

func (b blobHandler) Get(ctx context.Context, repo string, h v1.Hash) (io.ReadCloser, error) {
	if h == b.big.digest {
		return b.big.stream(), nil
	}
	return b.mem.Get(ctx, repo, h)
}

func (b blobHandler) Stat(ctx context.Context, repo string, h v1.Hash) (int64, error) {
	if h == b.big.digest {
		return b.big.length, nil
	}
	return b.mem.(registry.BlobStatHandler).Stat(ctx, repo, h)
}

func (b blobHandler) Put(ctx context.Context, repo string, h v1.Hash, rc io.ReadCloser) error {
	return b.mem.(registry.BlobPutHandler).Put(ctx, repo, h, rc)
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
