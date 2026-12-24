package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	d, err := parseDefinition([]byte("# comment\r\n\n IMAGE=repo/a:1=$(rm x)\r\nTRANSITION=reboot"))
	if want := (definition{Image: "repo/a:1=$(rm x)", Transition: "reboot"}); err != nil || d != want {
		t.Errorf("got %+v, %v", d, err)
	}
	for _, bad := range []string{"IMAGE", "TRANSISTION=reboot", "TRANSITION=halt", "export IMAGE=a"} {
		if _, err := parseDefinition([]byte(bad)); err == nil {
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
		{"TRANSITION alone", "web", fakeS3{own: "TRANSITION=reboot"}, "", "", "", "definitions/web/rc.local", "without IMAGE"},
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
	// An S3 failure must never look like a missing file: the baked script wipes a disk.
	for _, key := range []string{own, install, "instances/i-1/rc.local", "definitions/default/definition.env"} {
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
		{"instance set i-1 --definition web", ""},
		{"instance install i-1", ""},
		{"instance show i-1", "IMAGE=a/b:1\nTRANSITION=reboot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=definitions/web/rc.local\nINSTALL=pending\nPROBLEM=\n"},
		{"instance cancel i-1", ""},
		{"definition delete-rc-local web", ""},
		{"instance delete i-1", ""},
		{"instance show i-1 --group-id web --bucket c", "IMAGE=a/b:1\nTRANSITION=reboot\nSOURCE=definitions/web/definition.env\nRC_LOCAL=\nINSTALL=none\nPROBLEM=\n"},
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
		"instance install", "instance start i-1",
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
