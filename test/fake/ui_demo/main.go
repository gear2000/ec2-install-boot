// The UI against a fake of AWS and of Docker Hub, with a filled bucket, so that a person or a browser test can use it.
//
// usage: ui_demo UI_BINARY
//
// The fake of Docker Hub is on 127.0.0.1:443 with its own certificate, which the UI trusts through SSL_CERT_FILE.
// The container must give index.docker.io the address 127.0.0.1. The fake of EC2 acts on a reboot as the machines do:
// stage 0 writes its report a few seconds later, and the SSM agent answers again 12 seconds after the last report.
//
// Used by: task ui-demo and task ui-test
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/gear2000/ec2-install-boot/test/fakeaws"
)

const (
	rocky  = "docker.io/config0/ec2-boot-image-rocky"
	ubuntu = "docker.io/config0/ec2-boot-image-ubuntu"
	// The commit that stage 0 puts in its reports.
	commit = "5f0c1b8e7a3d49a6b2c1e8f04d7a9b3c6e1f2a85"
)

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// serveHub serves the images on 127.0.0.1:443 as index.docker.io, and returns the file with the certificate.
func serveHub(dir string, images []string) string {
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "index.docker.io"}, DNSNames: []string{"index.docker.io"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der := must(x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key))
	certificate := must(x509.ParseCertificate(der))
	file := filepath.Join(dir, "hub.pem")
	check(os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))

	listener := must(tls.Listen("tcp", "127.0.0.1:443", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}))
	go func() {
		log.Fatal(http.Serve(listener, registry.New(registry.Logger(log.New(io.Discard, "", 0)))))
	}()

	trust := x509.NewCertPool()
	trust.AddCert(certificate)
	push := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: trust},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:443")
		},
	}
	for _, image := range images {
		check(remote.Write(must(name.ParseReference(image)), empty.Image, remote.WithTransport(push)))
	}
	return file
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: ui_demo UI_BINARY")
	}
	tmp := must(os.MkdirTemp("", "ec2-install-boot-ui-demo-*"))
	dir := filepath.Join(tmp, "bucket")
	write := func(key, body string, ago time.Duration) {
		name := filepath.Join(dir, key)
		check(os.MkdirAll(filepath.Dir(name), 0o755))
		check(os.WriteFile(name+".part", []byte(body), 0o644))
		at := time.Now().Add(-ago)
		check(os.Chtimes(name+".part", at, at))
		check(os.Rename(name+".part", name))
	}

	var images []string
	for _, base := range []string{rocky + ":10", rocky + ":9", ubuntu + ":26.04"} {
		images = append(images, base+"-stage1", base+"-stage2")
	}
	caFile := serveHub(tmp, images)

	pair := func(base, tag string) string {
		return "STAGE1_IMAGE=" + base + ":" + tag + "-stage1\nSTAGE2_IMAGE=" + base + ":" + tag + "-stage2\n"
	}
	write("definitions/default/definition.env", pair(rocky, "10"), 48*time.Hour)
	write("definitions/web/definition.env", pair(rocky, "9")+"STAGE2_SCRIPTS=10-hostname.sh,30-agent.sh\n", 26*time.Hour)
	write("definitions/api/definition.env", pair(ubuntu, "26.04")+"TRANSITION=kexec\nSTAGE2_SCRIPTS=20-ssh-keys.sh\n", 5*time.Hour)
	write("scripts/10-hostname.sh", "#!/bin/bash\nset -euo pipefail\n# Name the machine after its EC2 name tag.\ntoken=$(curl -fsS -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token)\nhostnamectl set-hostname \"$(curl -fsS -H \"X-aws-ec2-metadata-token: $token\" http://169.254.169.254/latest/meta-data/tags/instance/Name)\"\n", 30*time.Hour)
	write("scripts/20-ssh-keys.sh", "#!/bin/bash\nset -euo pipefail\n# Let the operators in.\ninstall -d -m 700 /root/.ssh\nec2-install-boot self get keys/operators > /root/.ssh/authorized_keys\n", 6*time.Hour)
	write("scripts/30-agent.sh", "#!/bin/bash\nset -euo pipefail\nsystemctl enable --now amazon-ssm-agent\n", 30*time.Hour)
	write("scratch/notes.txt", "to delete\n", 72*time.Hour)

	// The reports are as stage 0 writes them: a line with the time, the commit and the word, then what its service logged.
	report := func(id, word string, ago time.Duration, lines ...string) {
		text := time.Now().Add(-ago).UTC().Format(time.RFC3339) + " " + commit + " " + word + "\n"
		for _, l := range lines {
			text += l + "\n"
		}
		write("instances/"+id+"/report", text, ago)
	}
	// What stage 0 logs for an install, in its order: the last lines of its service.
	installed := func(base, tag string) []string {
		one, two := base+":"+tag+"-stage1", base+":"+tag+"-stage2"
		return []string{
			"looking up " + one + " and " + two,
			"writing the stage 1 files of " + one + " to disk 0",
			"wrote the stage 1 files of " + one + " to disk 0: /run/ec2-install-boot/disk0/stage1-initrd.img 62M /run/ec2-install-boot/disk0/stage1-vmlinuz 15M",
			"installing " + two + " on /dev/nvme1n1",
			"installed " + two + " on /dev/nvme1n1",
			"deleted install in S3",
			"both stages are installed: rebooting into stage 1",
		}
	}
	const (
		web1, web2, web3, web4 = "i-0a1b2c3d4e5f60718", "i-0b7e41c9a2d835f06", "i-04c9d8e17f6a2b350", "i-0e52f1a6b9c3d7480"
		api1, api2, db1        = "i-09d3a7c5e1f8b2640", "i-03f6b8d2a4e917c5d", "i-0c18e5f3d7a9b4262"
	)
	report(web1, "left", 3*time.Hour, installed(rocky, "9")...)
	report(web2, "left", 26*time.Hour, installed(rocky, "9")...)
	report(web3, "stays", 20*time.Minute, "hold is in S3: staying in stage 0. No disk is touched, and every other file in S3 is left as it is")
	write("instances/"+web3+"/hold", "", 21*time.Minute)
	report(web4, "runs", 90*time.Second, installed(rocky, "9")[:2]...)
	write("instances/"+web4+"/install", "", 3*time.Minute)
	report(api1, "stays", 12*time.Minute,
		"stage 1 could not boot stage 2: kernel panic - not syncing: VFS: Unable to mount root fs on unknown-block(259,2)",
		"staying in stage 0. A reboot tries stage 1 again, and install in S3 installs both stages again")
	report(api2, "left", 5*24*time.Hour, installed(ubuntu, "26.04")...)
	report(db1, "left", 40*time.Hour, installed(rocky, "10")...)
	write("instances/"+db1+"/definition.env", "TRANSITION=kexec\n", 40*time.Hour)

	machine := func(name, group string, ping time.Duration) *fakeaws.Instance {
		i := fakeaws.New(group)
		i.Tags["Name"] = name
		i.Ping = time.Now().Add(-ping)
		return i
	}
	instances := map[string]*fakeaws.Instance{
		web1: machine("web-01", "web", 40*time.Second), web2: machine("web-02", "web", 2*time.Minute),
		web3: machine("web-03", "web", 3*time.Minute), web4: machine("web-04", "web", 90*time.Second),
		api1: machine("api-01", "api", 4*time.Minute), api2: machine("api-02", "api", 0), db1: machine("db-01", "", time.Minute),
	}
	instances[api2].State = "stopped"
	instances[api2].Ping = time.Time{}

	srv := &fakeaws.Server{Dir: dir, Instances: instances}
	exists := func(id, file string) bool {
		_, err := os.Stat(filepath.Join(dir, "instances", id, file))
		return err == nil
	}
	// What stage 0 reported last: its third word.
	lastWord := func(id string) string {
		data, _ := os.ReadFile(filepath.Join(dir, "instances", id, "report"))
		first, _, _ := strings.Cut(string(data), "\n")
		fields := strings.Fields(first)
		return fields[len(fields)-1]
	}
	// A reboot: stage 0 reports a little later, when it runs: with hold or install, and when it stayed before, because
	// then it runs once more. The SSM agent answers last, more than 10 seconds after the report and the reboot, which is
	// when the UI takes stage 2 as up.
	srv.Rebooted = func(id string) {
		go func() {
			time.Sleep(3 * time.Second)
			switch {
			case exists(id, "hold"):
				report(id, "stays", 0, "hold is in S3: staying in stage 0. No disk is touched, and every other file in S3 is left as it is")
			case exists(id, "install") && !exists(id, "local"):
				report(id, "runs", 0, installed(rocky, "10")[0])
				time.Sleep(6 * time.Second)
				check(os.Remove(filepath.Join(dir, "instances", id, "install")))
				report(id, "left", 0, installed(rocky, "10")...)
			case lastWord(id) == "stays":
				report(id, "left", 0, "nothing is pending in S3: rebooting into stage 1")
			}
			time.Sleep(12 * time.Second)
			instances[id].Ping = time.Now()
		}()
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	cmd := exec.Command(os.Args[1], "ui", "--listen", "127.0.0.1:8484")
	cmd.Env = append(os.Environ(),
		"AWS_ENDPOINT_URL="+ts.URL, "AWS_REGION=eu-west-1",
		"AWS_ACCESS_KEY_ID="+fakeaws.OperatorKey, "AWS_SECRET_ACCESS_KEY=secret", "AWS_SESSION_TOKEN=",
		"AWS_CONFIG_FILE=/none", "AWS_SHARED_CREDENTIALS_FILE=/none",
		"SSL_CERT_FILE="+caFile,
		"EC2_INSTALL_BOOT_BUCKET="+fakeaws.Bucket)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// Keep the Host header so the UI checks it and the browser's origin.
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:8484"})
	go func() {
		log.Fatal(http.ListenAndServe(":8485", proxy))
	}()
	fmt.Println("Open http://127.0.0.1:8484/")
	check(cmd.Run())
}
