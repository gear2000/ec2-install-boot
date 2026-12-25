package main

import (
	"context"
	"errors"
	"log"
	"os"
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
	var warnings strings.Builder
	log.SetOutput(&warnings)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(os.Stderr); log.SetFlags(log.LstdFlags) })
	d, err := parseDefinition("f", []byte("# comment\r\n\n STAGE2_IMAGE=repo/a:1=$(rm x)\r\nSTAGE1_IMAGE=repo/a:1-stage1\nTRANSITION=kexec\nTRANSISTION=kexec\nIMAGE=old\nexport A=b"))
	if want := (definition{Stage1Image: "repo/a:1-stage1", Stage2Image: "repo/a:1=$(rm x)", Transition: "kexec"}); err != nil || d != want {
		t.Errorf("got %+v, %v", d, err)
	}
	if want := "warning: f line 6: the unknown key \"TRANSISTION\" is ignored\n" +
		"warning: f line 7: the unknown key \"IMAGE\" is ignored\n" +
		"warning: f line 8: the unknown key \"export A\" is ignored\n"; warnings.String() != want {
		t.Errorf("warnings: %q", warnings.String())
	}
	if d, err := parseDefinition("f", []byte("TRANSITION=switchroot")); err != nil || d.Transition != "switchroot" {
		t.Errorf("switchroot: got %+v, %v", d, err)
	}
	// reboot is gone with the GRUB entry that booted disk 1.
	for _, bad := range []string{"STAGE2_IMAGE", "TRANSITION=reboot", "TRANSITION=halt"} {
		if _, err := parseDefinition("f", []byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if s := (definition{Transition: "kexec", Stage1Image: "a", Definition: "web"}).String(); s != "DEFINITION=web\nSTAGE1_IMAGE=a\nTRANSITION=kexec\n" {
		t.Errorf("String: %q", s)
	}
}

func TestResolve(t *testing.T) {
	const own, install = "instances/i-1/definition.env", "instances/i-1/install"
	const def, web, db = "definitions/default/definition.env", "definitions/web/definition.env", "definitions/db/definition.env"
	base := fakeS3{
		def:                            "STAGE1_IMAGE=default-1\nSTAGE2_IMAGE=default-2",
		"definitions/default/rc.local": "",
		web:                            "STAGE2_IMAGE=web-2\nTRANSITION=kexec",
		"definitions/web/rc.local":     "",
		db:                             "STAGE1_IMAGE=db-1\nSTAGE2_IMAGE=db-2",
	}
	type keys struct{ s1, s1From, s2, s2From, tr, trFrom string }
	tests := []struct {
		name, group string
		extra       fakeS3
		want        keys
		rc          string
	}{
		{"each key comes from the first file that has it", "web", nil,
			keys{"default-1", def, "web-2", web, "kexec", web}, "definitions/web/rc.local"},
		{"the file of the instance comes first", "web", fakeS3{own: "STAGE1_IMAGE=own-1\nTRANSITION=switchroot"},
			keys{"own-1", own, "web-2", web, "switchroot", own}, "definitions/web/rc.local"},
		{"DEFINITION takes the place of the group", "web", fakeS3{own: "DEFINITION=db"},
			keys{"db-1", db, "db-2", db, "switchroot", "(the default)"}, "definitions/default/rc.local"},
		{"DEFINITION, then the default", "web", fakeS3{own: "DEFINITION=db", db: "TRANSITION=kexec"},
			keys{"default-1", def, "default-2", def, "kexec", db}, "definitions/default/rc.local"},
		{"no group", "", nil, keys{"default-1", def, "default-2", def, "switchroot", "(the default)"}, "definitions/default/rc.local"},
		{"a group without a folder", "nope", nil, keys{"default-1", def, "default-2", def, "switchroot", "(the default)"}, "definitions/default/rc.local"},
		{"own rc.local wins", "web", fakeS3{"instances/i-1/rc.local": ""}, keys{"default-1", def, "web-2", web, "kexec", web}, "instances/i-1/rc.local"},
		{"an rc.local in a group folder without definition.env", "g", fakeS3{"definitions/g/rc.local": ""},
			keys{"default-1", def, "default-2", def, "switchroot", "(the default)"}, "definitions/g/rc.local"},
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
			got := keys{r.Stage1Image, r.Stage1From, r.Stage2Image, r.Stage2From, r.Transition, r.TransitionFrom}
			if got != tt.want || r.RCLocal != tt.rc || r.Problem != "" {
				t.Errorf("got  %+v %q %q\nwant %+v %q", got, r.RCLocal, r.Problem, tt.want, tt.rc)
			}
		})
	}

	// A missing image is no error until stage 0 installs: then it is the reason it fails.
	r, err := resolve(t.Context(), fakeS3{install: "", web: "STAGE2_IMAGE=web-2"}, "i-1", "web")
	if err != nil || !r.Install || r.Problem != "no STAGE1_IMAGE in "+own+", "+web {
		t.Errorf("no STAGE1_IMAGE: got %+v, %v", r, err)
	}
	if want := "stage 1 hands over to stage 0, which fails and stays: " + r.Problem; r.next() != want {
		t.Errorf("no STAGE1_IMAGE: next boot %q", r.next())
	}
	r, err = resolve(t.Context(), fakeS3{}, "i-1", "")
	if err != nil || r.Problem != "no STAGE1_IMAGE and no STAGE2_IMAGE in "+own || r.next() != "stage 1 boots stage 2 by switchroot" {
		t.Errorf("an empty bucket: got %+v, %v, next boot %q", r, err, r.next())
	}

	// A mistake is an error, never a reason to go on to the next file.
	for name, s := range map[string]fakeS3{
		"DEFINITION without a folder":  {own: "DEFINITION=nope"},
		"a wrong TRANSITION":           {own: "TRANSITION=reboot"},
		"a line without =":             {web: "STAGE2_IMAGE"},
		"DEFINITION in a definition":   {def: "DEFINITION=web"},
		"a wrong TRANSITION, default": {def: "TRANSITION=halt"},
	} {
		if _, err := resolve(t.Context(), s, "i-1", "web"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	// hold wins over everything, and nothing else is read: not even a broken definition.env.
	held := fakeS3{"instances/i-1/hold": "", install: "", "instances/i-1/local": "", "instances/i-1/rc.local": "", own: "TRANSITION=halt"}
	r, err = resolve(t.Context(), held, "i-1", "")
	if err != nil || r != (resolved{Hold: true, Local: true, Install: true}) {
		t.Errorf("hold: got %+v, %v", r, err)
	}
	images := fakeS3{def: "STAGE1_IMAGE=a\nSTAGE2_IMAGE=b"}
	with := func(files ...string) fakeS3 {
		s := fakeS3{}
		for k, v := range images {
			s[k] = v
		}
		for _, f := range files {
			s["instances/i-1/"+f] = ""
		}
		return s
	}
	const elseStage0 = "boot stage 1, which then does what NEXT_BOOT says. Stage 0 stays if disk 0 has no stage 1, " +
		"and once after stage 1 could not boot stage 2"
	const installs = "installs a as stage 1 and b on disk 1, then boots stage 1, which boots stage 2 by switchroot"
	for _, tt := range []struct {
		s                fakeS3
		next, nextStage0 string
	}{
		{with("hold", "local", "install"), "stage 1 hands over to stage 0, which stays in memory and touches no disk (hold)",
			"stay in memory and touch no disk (hold)"},
		{with("local", "install"), "stage 1 boots stage 2 by switchroot (local). install is left in S3", elseStage0},
		{with("local"), "stage 1 boots stage 2 by switchroot (local)", elseStage0},
		{with("install"), "stage 1 hands over to stage 0, which " + installs, installs},
		{with(), "stage 1 boots stage 2 by switchroot", elseStage0},
		{with("install", "rc.local"), "stage 1 hands over to stage 0, which runs instances/i-1/rc.local in place of the baked script",
			"run instances/i-1/rc.local in place of the baked script"},
		{with("rc.local"), "stage 1 boots stage 2 by switchroot", "run instances/i-1/rc.local in place of the baked script"},
	} {
		r, err := resolve(t.Context(), tt.s, "i-1", "")
		if err != nil || r.next() != tt.next || r.nextInStage0() != tt.nextStage0 {
			t.Errorf("%v: next boot %q, in stage 0 %q, %v", tt.s, r.next(), r.nextInStage0(), err)
		}
	}

	// An S3 failure must never look like a missing file: stage 0 wipes a disk, and hold must
	// never turn into an install.
	for _, key := range []string{own, install, "instances/i-1/hold", "instances/i-1/local", "instances/i-1/rc.local", def} {
		if _, err := resolve(t.Context(), fakeS3{key: "S3 IS DOWN"}, "i-1", ""); err == nil {
			t.Errorf("S3 is down for %s: no error", key)
		}
	}
}
