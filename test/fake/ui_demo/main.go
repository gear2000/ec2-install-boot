// Start fake AWS with a filled bucket and run ec2-install-boot ui. Used by: task ui-demo
package main

import (
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gear2000/ec2-install-boot/test/fakeaws"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: ui_demo UI_BINARY")
	}
	dir, err := os.MkdirTemp("", "ec2-install-boot-ui-demo-*")
	if err != nil {
		log.Fatal(err)
	}
	write := func(key, body string) {
		name := filepath.Join(dir, key)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	one := "http://registry.invalid/os:1-stage1"
	two := "http://registry.invalid/os:1"
	write("definitions/default/definition.env", "STAGE1_IMAGE="+one+"\nSTAGE2_IMAGE="+two+"\n")
	write("definitions/web/definition.env", "STAGE1_IMAGE="+one+"\nSTAGE2_IMAGE="+two+"\nTRANSITION=switchroot\nSTAGE0_SCRIPTS=demo.sh\n")
	write("definitions/api/definition.env", "STAGE1_IMAGE="+one+"\nSTAGE2_IMAGE="+two+"\n")
	write("scripts/demo.sh", "#!/bin/sh\n/usr/local/lib/ec2-install-boot/boot.sh --built-in\n")
	write("scripts/hostname.sh", "#!/bin/sh\nhostname\n")
	write("definitions/bad/definition.env", "TRANSISTION=kexec\n")
	inst := func(id, group string, files ...string) *fakeaws.Instance {
		i := fakeaws.New(group)
		for _, f := range files {
			write("instances/"+id+"/"+f, "")
		}
		return i
	}
	instances := map[string]*fakeaws.Instance{
		"i-0a1": inst("i-0a1", "web"),
		"i-0a2": inst("i-0a2", "web", "install"),
		"i-0a3": inst("i-0a3", "web", "hold"),
		"i-0a4": inst("i-0a4", "web", "local", "install"),
		"i-0b1": inst("i-0b1", "api"),
	}
	report := func(id string) {
		write("instances/"+id+"/report", time.Now().UTC().Format("2006-01-02 15:04:05")+" demo stays\nline one\n")
	}
	report("i-0a3")
	srv := &fakeaws.Server{Dir: dir, Instances: instances}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	env := append(os.Environ(),
		"AWS_ENDPOINT_URL="+ts.URL,
		"AWS_REGION=eu-west-1",
		"AWS_ACCESS_KEY_ID="+fakeaws.OperatorKey,
		"AWS_SECRET_ACCESS_KEY=secret",
		"AWS_SESSION_TOKEN=",
		"AWS_CONFIG_FILE=/none",
		"AWS_SHARED_CREDENTIALS_FILE=/none",
		"EC2_INSTALL_BOOT_BUCKET="+fakeaws.Bucket,
	)
	fmt.Println("Fake AWS at", ts.URL)
	fmt.Println("Open http://127.0.0.1:8484/")
	execCmd := exec.Command(os.Args[1], "ui", "--listen", "127.0.0.1:8484")
	execCmd.Env = env
	execCmd.Stdout = os.Stdout
	execCmd.Stderr = os.Stderr
	if err := execCmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() != 0 {
			os.Exit(ee.ExitCode())
		}
		if errno, ok := err.(syscall.Errno); ok {
			log.Fatal(errno)
		}
		log.Fatal(err)
	}
}