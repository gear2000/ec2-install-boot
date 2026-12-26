package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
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

func TestParseDefinition(t *testing.T) {
	var warnings []string
	parse := func(key, text string) (definition, error) {
		warnings = nil
		return parseDefinition(key, []byte(text), func(w string) { warnings = append(warnings, w) })
	}
	d, err := parse("f", "# comment\r\n\n STAGE2_IMAGE=repo/a:1=$(rm x)\r\nSTAGE1_IMAGE=repo/a:1-stage1\nTRANSITION=kexec\nSTAGE0_SCRIPTS=\n"+
		"TRANSISTION=kexec\nIMAGE=old\nexport A=b")
	if want := (definition{"STAGE1_IMAGE": "repo/a:1-stage1", "STAGE2_IMAGE": "repo/a:1=$(rm x)", "TRANSITION": "kexec"}); err != nil || !maps.Equal(d, want) {
		t.Errorf("got %+v, %v", d, err)
	}
	if want := []string{`f line 7: the unknown key "TRANSISTION" is ignored`, `f line 8: the unknown key "IMAGE" is ignored`,
		`f line 9: the unknown key "export A" is ignored`}; !slices.Equal(warnings, want) {
		t.Errorf("warnings: %q", warnings)
	}
	if d, err := parse("f", "TRANSITION=switchroot"); err != nil || d["TRANSITION"] != "switchroot" {
		t.Errorf("switchroot: got %+v, %v", d, err)
	}
	// reboot is gone with the GRUB entry that booted disk 1.
	for _, bad := range []string{"STAGE2_IMAGE", "TRANSITION=reboot", "TRANSITION=halt"} {
		if _, err := parse("f", bad); !errors.As(err, new(mistake)) {
			t.Errorf("%q: got %v", bad, err)
		}
	}
	if s := (definition{"TRANSITION": "kexec", "STAGE1_IMAGE": "a", "DEFINITION": "web", "STAGE2_IMAGE": ""}).String(); s != "DEFINITION=web\nSTAGE1_IMAGE=a\nTRANSITION=kexec\n" {
		t.Errorf("String: %q", s)
	}
}

func TestResolve(t *testing.T) {
	const own, install = "instances/i-1/definition.env", "instances/i-1/install"
	const def, web, db = "definitions/default/definition.env", "definitions/web/definition.env", "definitions/db/definition.env"
	const none = "(the default)"
	base := fakeS3{
		def: "STAGE1_IMAGE=default-1\nSTAGE2_IMAGE=default-2\nSTAGE0_SCRIPTS=d1,d2\nSTAGE2_SCRIPTS=d3",
		web: "STAGE2_IMAGE=web-2\nTRANSITION=kexec\nSTAGE0_SCRIPTS=w2,w1",
		db:  "STAGE1_IMAGE=db-1\nSTAGE2_IMAGE=db-2",
	}
	// Each row has the values of STAGE0_SCRIPTS, STAGE2_SCRIPTS, STAGE1_IMAGE, STAGE2_IMAGE and TRANSITION. A list
	// comes from one file as a whole.
	for _, tt := range []struct {
		name, group string
		extra       fakeS3
		want        [5]setting
	}{
		{"each key comes from the first file that has it", "web", nil,
			[5]setting{{"w2,w1", web}, {"d3", def}, {"default-1", def}, {"web-2", web}, {"kexec", web}}},
		{"the file of the instance comes first", "web", fakeS3{own: "STAGE1_IMAGE=own-1\nTRANSITION=switchroot\nSTAGE0_SCRIPTS=o1\nSTAGE2_SCRIPTS=o2"},
			[5]setting{{"o1", own}, {"o2", own}, {"own-1", own}, {"web-2", web}, {"switchroot", own}}},
		{"DEFINITION takes the place of the group", "web", fakeS3{own: "DEFINITION=db"},
			[5]setting{{"d1,d2", def}, {"d3", def}, {"db-1", db}, {"db-2", db}, {"switchroot", none}}},
		{"DEFINITION, then the default", "web", fakeS3{own: "DEFINITION=db", db: "TRANSITION=kexec"},
			[5]setting{{"d1,d2", def}, {"d3", def}, {"default-1", def}, {"default-2", def}, {"kexec", db}}},
		{"no group", "", nil,
			[5]setting{{"d1,d2", def}, {"d3", def}, {"default-1", def}, {"default-2", def}, {"switchroot", none}}},
		{"a group without a definition", "nope", nil,
			[5]setting{{"d1,d2", def}, {"d3", def}, {"default-1", def}, {"default-2", def}, {"switchroot", none}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := maps.Clone(base)
			maps.Copy(s, tt.extra)
			r, err := resolve(t.Context(), s, "i-1", tt.group)
			if err != nil {
				t.Fatal(err)
			}
			for i, key := range keys[1:] {
				if r.found[key] != tt.want[i] {
					t.Errorf("%s: got %q, want %q", key, r.found[key], tt.want[i])
				}
			}
			if r.problem != "" {
				t.Errorf("problem %q", r.problem)
			}
		})
	}

	// A missing image is no error until stage 0 installs: then it is the reason it fails.
	r, err := resolve(t.Context(), fakeS3{install: "", web: "STAGE2_IMAGE=web-2"}, "i-1", "web")
	if err != nil || !r.install || r.problem != "no STAGE1_IMAGE in "+own+", "+web {
		t.Errorf("no STAGE1_IMAGE: got %+v, %v", r, err)
	}
	if r, err = resolve(t.Context(), fakeS3{}, "i-1", ""); err != nil || r.problem != "no STAGE1_IMAGE and no STAGE2_IMAGE in "+own {
		t.Errorf("an empty bucket: got %+v, %v", r, err)
	}

	// A mistake is an error, never a reason to go on to the next file.
	for name, s := range map[string]fakeS3{
		"DEFINITION without a definition": {own: "DEFINITION=nope"},
		"a wrong TRANSITION":              {own: "TRANSITION=reboot"},
		"a line without =":                {web: "STAGE2_IMAGE"},
		"DEFINITION in a definition":      {def: "DEFINITION=web"},
		"a wrong TRANSITION, default":     {def: "TRANSITION=halt"},
	} {
		if _, err := resolve(t.Context(), s, "i-1", "web"); !errors.As(err, new(mistake)) {
			t.Errorf("%s: got %v", name, err)
		}
	}

	// An S3 failure must never look like a missing file: stage 0 wipes a disk, and hold must
	// never turn into an install.
	for _, key := range []string{own, install, "instances/i-1/hold", "instances/i-1/local", def} {
		if _, err := resolve(t.Context(), fakeS3{key: "S3 IS DOWN"}, "i-1", ""); err == nil || errors.As(err, new(mistake)) {
			t.Errorf("S3 is down for %s: got %v", key, err)
		}
	}
	// Stage 1 ignores both lists. A mistake in one, or a script that is not there, must not keep it from booting stage 2.
	if _, err := resolve(t.Context(), fakeS3{def: "STAGE0_SCRIPTS=x,,y z\nSTAGE2_SCRIPTS=x", "scripts/x": "S3 IS DOWN"}, "i-1", ""); err != nil {
		t.Errorf("the lookup reads the scripts: %v", err)
	}
}

// stage0.sh and stage1.sh compare whole lines of this output. A change here is a change there.
func TestSelfShowIsFrozen(t *testing.T) {
	files := fakeS3{"instances/i-1/install": "", "instances/i-1/local": "",
		"definitions/default/definition.env": "STAGE0_SCRIPTS=10-a,20-b\nSTAGE2_SCRIPTS=c\nSTAGE1_IMAGE=a:1-stage1\nSTAGE2_IMAGE=a:1"}
	const installLocal = "HOLD=no\nLOCAL=yes\nINSTALL=yes\nSTAGE0_SCRIPTS=10-a,20-b\nSTAGE2_SCRIPTS=c\nSTAGE1_IMAGE=a:1-stage1\nSTAGE2_IMAGE=a:1\n" +
		"TRANSITION=switchroot\nPROBLEM=\n"
	// hold wins over everything, and nothing else is read: not even a broken definition.env.
	held := maps.Clone(files)
	held["instances/i-1/hold"], held["instances/i-1/definition.env"] = "", "TRANSITION=halt"
	const hold = "HOLD=yes\nLOCAL=yes\nINSTALL=yes\nSTAGE0_SCRIPTS=\nSTAGE2_SCRIPTS=\nSTAGE1_IMAGE=\nSTAGE2_IMAGE=\nTRANSITION=\nPROBLEM=\n"
	const empty = "HOLD=no\nLOCAL=no\nINSTALL=no\nSTAGE0_SCRIPTS=\nSTAGE2_SCRIPTS=\nSTAGE1_IMAGE=\nSTAGE2_IMAGE=\nTRANSITION=switchroot\n" +
		"PROBLEM=no STAGE1_IMAGE and no STAGE2_IMAGE in instances/i-1/definition.env\n"
	for want, s := range map[string]fakeS3{installLocal: files, hold: held, empty: {}} {
		r, err := resolve(t.Context(), s, "i-1", "")
		if err != nil || r.String() != want {
			t.Errorf("got\n%s%v\nwant\n%s", r, err, want)
		}
		if strings.Count(r.String(), "\n") != 9 {
			t.Errorf("want one line for each key: %q", r)
		}
	}
}

// The UI reads many files at once, and all of them may warn.
func TestWarnOnceAtTheSameTime(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				warnOnce(fmt.Sprintf("test warning %d %d", i, j))
			}
		}()
	}
	wg.Wait()
}
