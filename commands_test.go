//go:build !stage1

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gear2000/ec2-install-boot/test/fakeaws"
)

// world is one bucket, EC2, SSM and a registry, and the CLI of an operator with the rights of the README.
type world struct {
	*fakeaws.Server
	t        *testing.T
	one, two string // a stage 1 image and a stage 2 image that are in the registry
}

const defaultFile = "definitions/default/definition.env"

// newWorld has the definition default, and the running instance i-1 with the group web.
func newWorld(t *testing.T) *world {
	w := &world{Server: &fakeaws.Server{Dir: t.TempDir(), Instances: map[string]*fakeaws.Instance{"i-1": fakeaws.New("web")}}, t: t}
	for name, value := range map[string]string{
		"AWS_ENDPOINT_URL": "http://" + serve(t, w.ServeHTTP), "AWS_REGION": "eu-west-1", "AWS_PROFILE": "",
		"AWS_ACCESS_KEY_ID": fakeaws.OperatorKey, "AWS_SECRET_ACCESS_KEY": "s", "AWS_SESSION_TOKEN": "",
		"AWS_CONFIG_FILE": "/none", "AWS_SHARED_CREDENTIALS_FILE": "/none", "EC2_INSTALL_BOOT_BUCKET": fakeaws.Bucket,
	} {
		t.Setenv(name, value)
	}
	registry := serve(t, newRegistry().ServeHTTP)
	w.one, w.two = push(t, registry+"/os:1-stage1"), push(t, registry+"/os:1")
	w.write(defaultFile, "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\n")
	return w
}

// write writes an object by hand, as an operator without the CLI does.
func (w *world) write(key, content string) {
	w.t.Helper()
	name := filepath.Join(w.Dir, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(content), 0o644)); err != nil {
		w.t.Fatal(err)
	}
}

// aged is write, some time ago.
func (w *world) aged(key, content string, ago time.Duration) {
	w.t.Helper()
	w.write(key, content)
	at := time.Now().Add(-ago)
	if err := os.Chtimes(filepath.Join(w.Dir, key), at, at); err != nil {
		w.t.Fatal(err)
	}
}

// bucket is every object with its content.
func (w *world) bucket() map[string]string {
	all := map[string]string{}
	err := filepath.WalkDir(w.Dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(name)
		key, _ := filepath.Rel(w.Dir, name)
		all[key] = string(data)
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return all
}

func (w *world) run(line string, want []string) (string, error) {
	w.t.Helper()
	var out strings.Builder
	err := run(strings.Fields(line), &out)
	for _, s := range want {
		if text := fmt.Sprint(out.String(), err); !strings.Contains(text, s) {
			w.t.Errorf("%s: the output has no %q:\n%s", line, s, text)
		}
	}
	return out.String(), err
}

// ok runs a command line that must work. Its output must have each of want.
func (w *world) ok(line string, want ...string) string {
	w.t.Helper()
	out, err := w.run(line, want)
	if err != nil {
		w.t.Fatalf("%s: %v\n%s", line, err, out)
	}
	return out
}

// fails runs a command line that must fail. Its output or its error must have each of want.
func (w *world) fails(line string, want ...string) {
	w.t.Helper()
	if out, err := w.run(line, want); err == nil {
		w.t.Errorf("%s: no error, want %q\n%s", line, want, out)
	} else if errors.As(err, new(unreachableError)) {
		w.t.Errorf("%s: a command of the operator must never end with status 75", line)
	}
}

// refused is fails, with the bucket as it was and no reboot.
func (w *world) refused(line string, want ...string) {
	w.t.Helper()
	before := w.bucket()
	w.Calls()
	w.fails(line, want...)
	if after := w.bucket(); !maps.Equal(before, after) {
		w.t.Errorf("%s changed the bucket:\n%v\n%v", line, before, after)
	}
	w.rebooted(line)
}

// rebooted checks which instances were rebooted since the last look at the calls.
func (w *world) rebooted(line string, want ...string) {
	w.t.Helper()
	var got []string
	for _, call := range w.Calls() {
		if id, ok := strings.CutPrefix(call, "ec2:RebootInstances "); ok {
			got = append(got, id)
		}
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("%s rebooted %v, want %v", line, got, want)
	}
}

// json runs a command line with --json.
func (w *world) json(line string, to any) {
	w.t.Helper()
	if out := w.ok(line + " --json"); json.Unmarshal([]byte(out), to) != nil {
		w.t.Fatalf("%s: not the JSON it should be:\n%s", line, out)
	}
}

func (w *world) show(id string) map[string]any {
	w.t.Helper()
	var r map[string]any
	w.json("instance show "+id, &r)
	return r
}

func (w *world) has(key string, want bool) {
	w.t.Helper()
	if _, ok := w.bucket()[key]; ok != want {
		w.t.Errorf("%s is in the bucket: %v, want %v", key, ok, want)
	}
}

func TestHelp(t *testing.T) {
	w := newWorld(t)
	if got := w.ok("--help"); got != usagePage() {
		t.Errorf("--help is not the usage page:\n%s", got)
	}
	for _, c := range commands {
		w.ok(c.name+" --help", "\n  "+c.name)
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "```\n"+usagePage()+"```\n") {
		t.Errorf("the usage block of the README is not the output of --help, which is:\n%s", usagePage())
	}
	w.ok("version", "unknown")
}

func TestWrongCommandLines(t *testing.T) {
	w := newWorld(t)
	for line, want := range map[string]string{
		"":                                       "usage:",
		"instance":                               `unknown command "instance"`,
		"instance stop i-1":                      `unknown command "instance stop"`,
		"instance show":                          "wrong number of arguments",
		"instance show i-1 i-2":                  "wrong number of arguments",
		"instance show web":                      `"web" is not a valid instance name`,
		"instance hold i-1 i-2/../x":             "is not a valid instance name",
		"instance show i-1 --yes":                "flag provided but not defined",
		"definition set default":                 "needs a key to set",
		"definition create a/b --stage1-image x": `"a/b" is not a valid definition name`,
		"definition set default --transition boot":      "it must be switchroot or kexec",
		"definition set default --stage2-image UPPER/x": "--stage2-image",
		"definition set default --stage0-script fix.sh": "flag provided but not defined",
		"definition set default --stage0-scripts a.sh":  "--stage0-scripts: scripts/a.sh does not exist",
		"instance set i-1 --stage2-scripts a.sh":        "--stage2-scripts: scripts/a.sh does not exist",
		"instance set i-1 --definition db":              "definitions/db/definition.env does not exist",
		"self report done":                              "the report is runs, stays or left",
	} {
		w.refused(line, want)
	}
	t.Setenv("EC2_INSTALL_BOOT_BUCKET", "")
	w.refused("instance list", "no bucket")
	w.ok("instance list --bucket "+fakeaws.Bucket, "i-1")
	w.refused("instance list --bucket other", "NoSuchBucket", "Check --bucket")
	t.Setenv("AWS_REGION", "")
	w.refused("instance list --bucket "+fakeaws.Bucket, "no AWS region")
}

func TestDefinition(t *testing.T) {
	w := newWorld(t)
	const web = "definitions/web/definition.env"
	w.refused("definition set web --transition kexec", "definition create web")
	w.ok("definition create web --stage2-image "+w.two+" --transition kexec", "web: STAGE2_IMAGE (not set) -> "+w.two, "the next install")
	w.refused("definition create web --transition kexec", "definition set web")
	w.write(web, w.bucket()[web]+"# by hand\n")
	w.ok("definition set web --stage1-image "+w.one, "STAGE1_IMAGE (not set) -> "+w.one)
	w.ok("definition set web --transition=", "TRANSITION kexec -> (not set)", "the next boot")
	if got, want := w.bucket()[web], "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\n"; got != want {
		t.Errorf("%s is\n%s, want\n%s", web, got, want)
	}
	w.ok("definition set web --stage1-image=", "warning: STAGE1_IMAGE comes from "+defaultFile+" and STAGE2_IMAGE from "+web)
	w.ok("definition show web", "STAGE1_IMAGE="+w.one+"\nSTAGE1_IMAGE_FROM="+defaultFile, "STAGE2_IMAGE_FROM="+web, "TRANSITION=switchroot\n")
	var names []string
	if w.json("definition list", &names); !slices.Equal(names, []string{"default", "web"}) {
		t.Errorf("definition list is %v", names)
	}
	w.refused("definition show db", "does not exist")

	// i-1 uses web only because of its tag. Without web it would use the default, and install that.
	w.refused("definition delete web", "in use by i-1")
	w.write("definitions/db/definition.env", "TRANSITION=kexec\n")
	w.ok("instance set i-1 --definition db")
	w.ok("definition delete web", "web: deleted")
	w.has(web, false)
	w.refused("definition delete web", "does not exist")
	w.refused("definition delete default", "in use by i-1")

	// Two operators at the same time: the second one is told, and the first change stays.
	first := "TRANSITION=switchroot\n"
	w.Fail = func(call string) (int, string) {
		if call == "s3:PutObject definitions/db/definition.env" {
			w.write("definitions/db/definition.env", first)
		}
		return 0, ""
	}
	w.fails("definition set db --stage2-image "+w.two, "somebody else changed definitions/db/definition.env")
	if got := w.bucket()["definitions/db/definition.env"]; got != first {
		t.Errorf("the change of the first operator is lost: %s", got)
	}
	for status, code := range map[int]string{409: "ConditionalRequestConflict", 412: "PreconditionFailed", 404: "NoSuchKey"} {
		w.Fail = func(call string) (int, string) {
			if strings.HasPrefix(call, "s3:PutObject") {
				return status, code
			}
			return 0, ""
		}
		w.refused("definition set db --stage2-image "+w.two, "somebody else changed")
	}
}

func TestScriptsOf(t *testing.T) {
	for list, want := range map[string][]string{
		"":                       nil,
		"50-install.sh":          {"50-install.sh"},
		"50-b.sh,10-a.sh,9-c.sh": {"10-a.sh", "50-b.sh", "9-c.sh"}, // bytes, not numbers
		"10-a,10-B,10_c,10-a":    {"10-B", "10-a", "10_c"},         // "B" comes before "a", and each script runs once
	} {
		if got, err := scriptsOf(list); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q gives %q, %v, want %q", list, got, err, want)
		}
	}
	for _, bad := range []string{" ", ",", "a.sh,", ",a.sh", "a.sh,,b.sh", "a.sh, b.sh", "a.sh b.sh", "a.sh;b.sh", "../a.sh", "x/a.sh", ".a.sh", "-a.sh", "*", "ä.sh"} {
		if got, err := scriptsOf(bad); err == nil {
			t.Errorf("%q gives %q, want an error", bad, got)
		}
	}
}

func TestScript(t *testing.T) {
	w := newWorld(t)
	local := func(content string) string {
		name := filepath.Join(t.TempDir(), "x")
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return name
	}
	const v1, v2 = "#!/bin/sh\necho 1\n", "#!/bin/sh\necho 2\n"
	w.refused("script set fix.sh "+local(" \n"), "is empty")
	w.refused("script set fix.sh "+local("#!/bin/sh\r\necho\r\n"), "Windows line ends")
	w.ok("script set fix.sh "+local(v1), "written to scripts/fix.sh. It is named by: no file", "Stage 2 gets it only at the next install")
	w.ok("script set fix.sh "+local(v1), "has this content already")
	w.write("scripts/10-disk.sh", v1)
	w.ok("definition set default --stage0-scripts fix.sh,10-disk.sh", "the next boot of stage 0")
	w.refused("definition set default --stage0-scripts fix.sh,", `--stage0-scripts: "" is not the name of a script`)
	w.refused("definition set default --stage0-scripts fix.sh,gone.sh", "scripts/gone.sh does not exist")
	w.refused("script set fix.sh "+local(v2), "has other content, and is named by: "+defaultFile+" (STAGE0_SCRIPTS)", "--yes")
	w.ok("script set fix.sh " + local(v2) + " --yes")
	if got := w.ok("script show fix.sh"); got != v2 {
		t.Errorf("script show is %q", got)
	}
	w.ok("script list", "10-disk.sh\nfix.sh\n")
	w.refused("script show other.sh", "does not exist")
	w.refused("script delete fix.sh", "is named by "+defaultFile+" (STAGE0_SCRIPTS)")

	// An instance's list takes the place of the definition's list.
	const own = "instances/i-1/definition.env"
	w.ok("definition set default --stage2-scripts fix.sh,10-disk.sh", "the next install")
	w.ok("instance set i-1 --stage2-scripts 10-disk.sh", "stage 0 runs 10-disk.sh, fix.sh, and stays when none of them calls the built-in flow. The flow boots stage 1")
	show := w.ok("instance show i-1",
		"STAGE0_SCRIPTS=fix.sh,10-disk.sh\nSTAGE0_SCRIPTS_FROM="+defaultFile+"\nSTAGE0_SCRIPTS_ORDER=10-disk.sh,fix.sh\n",
		"STAGE2_SCRIPTS=10-disk.sh\nSTAGE2_SCRIPTS_FROM="+own+"\nSTAGE2_SCRIPTS_ORDER=10-disk.sh\n", "NEXT=scripts\n")
	if strings.Contains(show, "PROBLEM=scripts") {
		t.Errorf("there is no problem:\n%s", show)
	}
	w.ok("definition show default", "STAGE2_SCRIPTS_ORDER=10-disk.sh,fix.sh\n")

	w.ok("instance install i-1", "stage 0 runs 10-disk.sh, fix.sh", "The flow wipes disk 1, installs "+w.two)
	w.refused("instance reboot i-1", "a pending install", "would wipe disk 1", "instance clear-install i-1")
	w.refused("instance reboot i-1 --yes", "a pending install")
	w.ok("instance clear-install i-1")

	w.ok("definition set default --stage0-scripts=")
	w.refused("script delete fix.sh", "is named by "+defaultFile+" (STAGE2_SCRIPTS)")
	w.ok("definition set default --stage2-scripts=")
	w.refused("script delete 10-disk.sh", "is named by "+own+" (STAGE2_SCRIPTS)")
	// Also a list with a mistake names the script, and a file with a mistake may name any.
	w.write(own, "STAGE2_SCRIPTS=10-disk.sh; fix.sh\n")
	w.refused("script delete fix.sh", "is named by "+own+" (STAGE2_SCRIPTS)")
	w.write(own, "what\n")
	w.refused("script delete fix.sh", "cannot be read, and may name fix.sh")
	w.ok("instance forget i-1")
	w.ok("script delete fix.sh", "deleted")
	w.has("scripts/fix.sh", false)
}

// hold, local and clear-install write first. Only the reboot can be left out.
func TestSaferCommands(t *testing.T) {
	w := newWorld(t)
	w.Instances["i-2"] = fakeaws.New("")
	w.Instances["i-2"].Tags["Name"] = "db-1"
	w.ok("instance hold i-1 i-2", "i-1: hold is set", "i-2 (db-1): hold is set", "touches no disk")
	w.rebooted("instance hold")
	w.ok("instance clear-hold i-1 i-2", "hold is removed")

	w.aged("instances/i-1/install", "", time.Hour)
	w.ok("instance hold i-1 --reboot", "Next boot: stage 0 stays in memory", "i-1: rebooted")
	w.rebooted("instance hold --reboot", "i-1")
	w.ok("instance hold i-1") // the file stays, with its age
	w.fails("instance hold i-1 --reboot", "was on hold already", "nothing was rebooted", "instance hold i-1 --reboot --yes")
	w.fails("instance hold i-2 i-1 --reboot", "it would reboot 2 instances")
	w.has("instances/i-2/hold", true)
	w.rebooted("the refused reboots")
	w.ok("instance hold i-1 i-2 --reboot --yes")
	w.rebooted("instance hold --reboot --yes", "i-1", "i-2")

	w.ok("instance local i-1", "local is set")
	w.ok("instance clear-install i-1", "install is removed", "An install that runs now goes on")
	w.has("instances/i-1/install", false)

	// A bucket that does not exist: no file is there, so the command must not say that the instance is held.
	w.refused("instance hold i-1 --bucket other", "NoSuchBucket", "Check --bucket")
	w.refused("instance local i-1 --bucket other --reboot", "NoSuchBucket", "nothing was rebooted")

	// A typing mistake, and an instance that reads another bucket: the file is there, and does nothing.
	w.fails("instance hold i-99", "EC2 does not know it", "no effect")
	w.Instances["i-2"].Tags["ec2-install-boot-bucket"] = "other"
	w.fails("instance hold i-2 --reboot", "names another bucket, other", "no effect")
	w.Instances["i-1"].State = "terminated"
	w.fails("instance local i-1", "it is terminated: this has no effect")
	w.refused("instance install i-1 --yes", "i-1: it is terminated")
	w.Instances["i-1"].State = "stopped"
	w.fails("instance local i-1 --reboot", "i-1 is stopped")
	w.rebooted("reboots without effect")

	// EC2 does not answer the operator: the machine must still be safe.
	w.ok("instance clear-hold i-1")
	w.Fail = func(call string) (int, string) {
		if call == "ec2:DescribeInstances" {
			return 403, "UnauthorizedOperation"
		}
		return 0, ""
	}
	w.ok("instance hold i-1", "hold is set", "Next boot: not read")
	w.has("instances/i-1/hold", true)
	w.fails("instance hold i-1 --reboot", "the files are written, but nothing was rebooted", "ec2:DescribeInstances")
	w.refused("instance clear-hold i-1", "nothing was written", "ec2:DescribeInstances")
}

// install, clear-hold, clear-local and reboot check every instance before the first write.
func TestRiskierCommands(t *testing.T) {
	w := newWorld(t)
	w.ok("instance install i-1", "install is set", "wipes disk 1, installs "+w.two+" with stage 1 "+w.one)
	w.rebooted("instance install")
	for _, c := range []string{"instance reboot i-1", "instance clear-hold i-1 --reboot", "instance clear-local i-1 --reboot"} {
		w.refused(c, "pending install", "instance clear-install i-1", "instance install i-1 --reboot")
		w.refused(c+" --yes", "pending install")
	}
	w.ok("instance hold i-1")
	w.refused("instance clear-hold i-1", "a pending install")
	w.refused("instance install i-1", "hold is set, so nothing will be installed")
	w.ok("instance clear-hold i-1 --yes")
	w.ok("instance local i-1", "install is left in S3")
	w.refused("instance clear-local i-1", "a pending install")
	w.ok("instance local i-1 --reboot", "i-1: rebooted") // local beside install: the reboot does not wipe
	w.rebooted("instance local --reboot", "i-1")
	w.refused("instance reboot i-1", "install is set in S3")
	w.refused("instance reboot i-1 --yes", "install is set in S3")
	w.ok("instance clear-local i-1 --yes")
	w.refused("instance clear-local i-1 --reboot", "pending install")
	w.refused("instance clear-local i-1 --reboot --yes", "pending install")
	w.ok("instance install i-1 --reboot", "i-1: rebooted")
	w.rebooted("instance install --reboot", "i-1")
	w.ok("instance clear-install i-1")

	w.aged("instances/i-1/hold", "", 3*time.Hour)
	w.refused("instance reboot i-1", "it is on hold since", "somebody may be at work on it")
	w.ok("instance clear-hold i-1 --reboot")
	w.rebooted("instance clear-hold --reboot", "i-1")

	for id, change := range map[string]func(*fakeaws.Instance){
		"i-a1": func(i *fakeaws.Instance) { i.State = "stopped" },
		"i-a2": func(i *fakeaws.Instance) { i.NoMetaTags = true },
		"i-a3": func(i *fakeaws.Instance) { i.NoProfile = true },
		"i-a4": func(i *fakeaws.Instance) { delete(i.Tags, "ec2-install-boot-bucket") },
		"i-a5": func(i *fakeaws.Instance) { i.Volumes = append(i.Volumes, "/dev/sdc") },
	} {
		w.Instances[id] = fakeaws.New("")
		change(w.Instances[id])
	}
	w.refused("instance install i-1 i-a1 --reboot --yes", "i-a1: it is stopped, so it cannot be rebooted")
	w.refused("instance install i-1 i-a2 --yes", "i-a2: tags are not allowed in its metadata")
	w.refused("instance install i-1 i-a3 --yes", "i-a3: it has no instance profile")
	w.refused("instance install i-1 i-a4 --yes", "i-a4: it has no tag ec2-install-boot-bucket")
	w.refused("instance install i-1 i-99 --yes", "EC2 does not know i-99", "instance forget i-99")
	w.ok("instance install i-a5", "/dev/sdc", "Their labels cannot be seen from here")
	w.refused("instance install i-1 i-a1", "this is for 2 instances", "INSTANCE_ID", "--yes")
	w.ok("instance install i-1 i-1") // the same instance
	w.ok("instance clear-install i-1")

	// An instance that reads another bucket: an install may be pending there, and nobody can see it from here.
	w.Instances["i-a6"] = fakeaws.New("")
	w.Instances["i-a6"].Tags["ec2-install-boot-bucket"] = "other"
	for _, c := range []string{"reboot i-a6", "clear-hold i-a6", "clear-hold i-a6 --reboot", "clear-local i-a6 --reboot"} {
		w.refused("instance "+c+" --yes", "i-a6: its tag ec2-install-boot-bucket names another bucket, other")
	}
	// A hold that was written here by mistake does not hold it, so forget may delete it.
	w.fails("instance hold i-a6", "no effect")
	w.ok("instance forget i-a6", "deleted 1 files: hold")

	// The images. What nobody can tell does not stop an install, what is missing does.
	w.ok("instance set i-1 --stage2-image " + w.two + "x")
	w.refused("instance install i-1", "the registry does not give the image "+w.two+"x")
	w.ok("instance set i-1 --stage2-image " + always(t, 429) + "/x:1")
	w.ok("instance install i-1", "not checked: ", "429")
	w.ok("instance clear-install i-1")
	w.write("instances/i-1/definition.env", "STAGE2_IMAGE=\"quoted\"\n")
	w.refused("instance install i-1", "could not parse reference")
	w.write(defaultFile, "STAGE2_IMAGE="+w.two+"\n")
	w.write("instances/i-1/definition.env", "")
	w.refused("instance install i-1 --yes", "no STAGE1_IMAGE in instances/i-1/definition.env, "+defaultFile)
	for _, list := range []string{"STAGE0_SCRIPTS=gone.sh", "STAGE2_SCRIPTS=gone.sh"} {
		w.write("instances/i-1/definition.env", "STAGE1_IMAGE="+w.one+"\n"+list+"\n")
		w.refused("instance install i-1 --yes", "instances/i-1/definition.env has "+list+", but scripts/gone.sh does not exist")
	}
	w.write("instances/i-1/definition.env", "STAGE1_IMAGE="+w.one+"\nSTAGE2_SCRIPTS=a.sh b.sh\n")
	w.refused("instance install i-1 --yes", `STAGE2_SCRIPTS is "a.sh b.sh": "a.sh b.sh" is not the name of a script`)
	w.write("instances/i-1/definition.env", "STAGE1_IMAGE="+w.one+"\n")
	w.ok("instance install i-1", "warning: STAGE1_IMAGE comes from instances/i-1/definition.env and STAGE2_IMAGE from "+defaultFile)

	w.ok("instance install i-1 --reboot", "rebooted")
	w.refused("instance reboot i-1 --yes", "pending install")
	w.write("instances/i-1/definition.env", "STAGE1_IMAGE="+w.one+"\nSTAGE2_SCRIPTS=gone.sh\n")
	w.refused("instance reboot i-1", "stage 0 cannot install yet", "scripts/gone.sh does not exist", "instance clear-install i-1")
	w.refused("instance clear-hold i-1 --reboot", "install is set")
}

// A failure in the middle of a fleet: what is done is done, and the rest is named and as it was.
func TestFailureInTheMiddle(t *testing.T) {
	w := newWorld(t)
	for _, id := range []string{"i-2", "i-3", "i-4", "i-5"} {
		w.Instances[id] = fakeaws.New("web")
	}
	failing := ""
	w.Fail = func(call string) (int, string) {
		if call == failing {
			return 403, "Denied"
		}
		return 0, ""
	}
	installed := func(want ...string) {
		t.Helper()
		for n := 1; n <= 5; n++ {
			id := fmt.Sprint("i-", n)
			w.has("instances/"+id+"/install", slices.Contains(want, id))
		}
	}
	const all = "instance install i-1 i-2 i-3 i-4 i-5 --reboot --yes"

	failing = "ec2:RebootInstances(dry run) i-1 i-2 i-3 i-4 i-5"
	w.refused(all, "nothing was rebooted", "ec2:RebootInstances")
	installed()

	failing = "s3:PutObject instances/i-3/install"
	w.fails(all, "i-2: rebooted", "Not done: i-4 i-5")
	installed("i-1", "i-2")
	w.rebooted(all, "i-1", "i-2")

	failing = "ec2:RebootInstances i-3"
	w.fails(all, "install is set and i-3 was NOT rebooted", "instance clear-install i-3", "Not done: i-4 i-5")
	installed("i-1", "i-2", "i-3")

	// forget deletes install first and hold last.
	for _, name := range []string{"hold", "install", "definition.env", "report"} {
		w.write("instances/i-99/"+name, "")
	}
	w.Calls()
	failing = "s3:DeleteObject instances/i-99/definition.env"
	w.fails("instance forget i-99", "Denied")
	if got, want := w.Calls(), []string{"s3:DeleteObject instances/i-99/install", failing}; !slices.Equal(got, want) {
		t.Errorf("forget sent %v, want %v", got, want)
	}
	w.has("instances/i-99/hold", true)
	failing = ""
	w.ok("instance forget i-99", "deleted 3 files: definition.env report hold")
	w.refused("instance forget i-1", "i-1 is running and has hold or install")
}

func TestInstanceSet(t *testing.T) {
	w := newWorld(t)
	const own = "instances/i-1/definition.env"
	w.write("definitions/db/definition.env", "TRANSITION=kexec\n")
	w.ok("instance set i-1 --definition db --stage2-image "+w.two, "i-1: DEFINITION (not set) -> db", "stage 2 boots by kexec")
	w.ok("instance set i-1 --stage2-image=", "STAGE2_IMAGE "+w.two+" -> (not set)")
	if got := w.bucket()[own]; got != "DEFINITION=db\n" {
		t.Errorf("%s is %q", own, got)
	}
	w.write(own, "what\n")
	w.refused("instance set i-1 --transition kexec", own+" line 1 is not KEY=value", "Fix the file by hand first")
	w.refused("instance set i-99 --transition kexec", "EC2 does not know i-99")
}

// The rows and the fields that automation reads.
func TestInstanceListAndShow(t *testing.T) {
	w := newWorld(t)
	w.write("definitions/web/definition.env", "TRANSITION=switchroot\n")
	w.write("definitions/db/definition.env", "TRANSITION=kexec\n")
	w.write("instances/i-2/definition.env", "DEFINITION=db\n")
	w.write("instances/i-3/hold", "") // gone
	w.write("instances/note.txt", "")
	w.Instances["i-2"] = fakeaws.New("web")
	w.Instances["i-4"] = fakeaws.New("web")
	w.Instances["i-4"].State, w.Instances["i-4"].Ping = "stopped", time.Time{}
	w.Instances["i-5"] = fakeaws.New("web")
	w.Instances["i-5"].Tags["ec2-install-boot-bucket"] = "other"
	w.aged("instances/i-1/install", "", 5*time.Minute)
	w.aged("instances/i-1/report", "2026-01-01T00:00:00Z abc stays\nline 1\nline \x1b[31m2\n", time.Minute)

	var rows []map[string]any
	w.json("instance list", &rows)
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprint(r["INSTANCE_ID"], " ", r["EC2_STATE"], " ", r["DEFINITION"], " ", r["NOW"], " ", r["SSM"]))
	}
	want := []string{"i-1 running web stage 0 stays Online", "i-2 running db unknown: no report Online",
		"i-3 gone default unknown: no report not registered", "i-4 stopped web unknown: no report not registered"}
	if !slices.Equal(got, want) {
		t.Errorf("instance list is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if files := rows[0]["FILES"].(map[string]any); len(files) != 1 || files["install"] == nil {
		t.Errorf("FILES of i-1 is %v", files)
	}
	w.ok("instance list", "INSTANCE_ID  NAME  EC2_STATE  DEFINITION", "install 5m")
	if got := w.ok("instance list --definition web --ids"); got != "i-1\n" { // i-2 uses db, i-4 is stopped
		t.Errorf("--definition web --ids is %q", got)
	}
	w.ok("instance list --definition web", "i-4")
	w.refused("instance list --definition wbe", "definitions/wbe/definition.env does not exist")

	r := w.show("i-1")
	names := []string{"INSTANCE_ID", "NAME", "EC2_STATE", "GROUP_ID", "NOW", "NOW_SINCE", "SSM", "SSM_LAST_PING", "HOLD", "HOLD_SINCE",
		"LOCAL", "LOCAL_SINCE", "INSTALL", "INSTALL_SINCE", "DEFINITION", "STAGE0_SCRIPTS", "STAGE0_SCRIPTS_FROM", "STAGE0_SCRIPTS_ORDER",
		"STAGE2_SCRIPTS", "STAGE2_SCRIPTS_FROM", "STAGE2_SCRIPTS_ORDER", "STAGE1_IMAGE", "STAGE1_IMAGE_FROM", "STAGE2_IMAGE", "STAGE2_IMAGE_FROM", "TRANSITION", "TRANSITION_FROM", "PROBLEM", "WARNING", "NEXT", "NEXT_BOOT", "STAGE0_COMMIT", "REPORT"}
	if slices.Sort(names); !slices.Equal(slices.Sorted(maps.Keys(r)), names) {
		t.Errorf("instance show has the fields %v", slices.Sorted(maps.Keys(r)))
	}
	if r["INSTALL"] != true || r["HOLD"] != false || r["HOLD_SINCE"] != "" || r["NEXT"] != "install" || r["STAGE0_COMMIT"] != "abc" ||
		fmt.Sprintf("%q", r["REPORT"]) != `["line 1" "line [31m2"]` {
		t.Errorf("instance show is %v", r)
	}
	w.refused("instance show i-99", "EC2 does not know i-99")

	// Without the right to ask SSM, the rest is still there, and SSM is null. S3 and EC2 are not optional.
	denied := "ssm:DescribeInstanceInformation"
	w.Fail = func(call string) (int, string) {
		if call == denied {
			return 403, "AccessDenied"
		}
		return 0, ""
	}
	if ssm, there := w.show("i-1")["SSM"]; ssm != nil || !there {
		t.Errorf("SSM is %v", ssm)
	}
	w.ok("instance list", "not read")
	denied = "ec2:DescribeInstances"
	w.refused("instance list", "ec2:DescribeInstances")
	// 403 is what S3 also says about a missing file. It never reads as "not there".
	denied = "s3:GetObject definitions/web/definition.env"
	w.refused("instance show i-1", "AccessDenied", "s3:ListBucket")
	w.refused("instance install i-1 --yes", "nothing was written")
}

// S3, EC2 and SSM give their lists in pages.
func TestPages(t *testing.T) {
	w := newWorld(t)
	w.PageSize = 5
	for n := 1; n <= 12; n++ {
		id := fmt.Sprintf("i-%x", n)
		w.Instances[id] = fakeaws.New("web")
		w.write("instances/"+id+"/hold", "")
	}
	var rows []map[string]any
	w.json("instance list", &rows)
	online := 0
	for _, r := range rows {
		if r["SSM"] == "Online" && r["FILES"].(map[string]any)["hold"] != nil {
			online++
		}
	}
	if len(rows) != 12 || online != 12 {
		t.Errorf("%d rows, %d online with hold, want 12", len(rows), online)
	}
}

func TestCheck(t *testing.T) {
	w := newWorld(t)
	// EC2 shows a terminated instance for about an hour. This one never had a folder, so there is nothing to forget.
	w.Instances["i-3"] = fakeaws.New("web")
	w.Instances["i-3"].State = "terminated"
	w.ok("check", "no errors in 1 definitions and 1 instances", "WARNING instance i-1: its tag ec2-install-boot-group-id is web")
	type result struct {
		Instances any `json:"INSTANCES"`
		Findings  []struct{ LEVEL, OBJECT, PROBLEM string }
	}
	var r result
	if w.json("check", &r); r.Instances != 1.0 || len(r.Findings) != 1 {
		t.Errorf("check --json is %v", r)
	}
	// An instance whose own file names the definition does not use its tag, so there is nothing to warn about.
	w.write("definitions/blue/definition.env", "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\n")
	w.write("instances/i-1/definition.env", "DEFINITION=blue\n")
	if w.json("check", &r); len(r.Findings) != 0 {
		t.Errorf("check of an instance with DEFINITION says %v", r.Findings)
	}

	w.write("definitions/web/definition.env", "STAGE2_IMAGE="+w.two+"x\nCOLOR=red\n")
	w.write("definitions/web/definiton.env", "")
	w.write("scripts/fix.sh", "")
	w.write("instances/i-99/hold", "")
	w.write("instances/i-1/definition.env", "STAGE0_SCRIPTS=fix.sh,gone.sh\nSTAGE2_SCRIPTS=fix.sh fix.sh\n")
	w.aged("instances/i-1/install", "", time.Hour)
	w.Instances["i-2"] = fakeaws.New("web")
	w.Instances["i-2"].NoMetaTags = true
	w.refused("check",
		"ERROR definitions/web/definition.env: the registry does not give the image "+w.two+"x",
		`WARNING definitions/web/definition.env: line 2: the unknown key "COLOR" is ignored`,
		"WARNING definitions/web/definiton.env: nothing reads an object with this name",
		"WARNING instance i-99: it is gone, and its folder is still there",
		"ERROR instance i-1: instances/i-1/definition.env has STAGE0_SCRIPTS=fix.sh,gone.sh, but scripts/gone.sh does not exist",
		`ERROR instance i-1: instances/i-1/definition.env: STAGE2_SCRIPTS is "fix.sh fix.sh": "fix.sh fix.sh" is not the name of a script`,
		"WARNING instance i-1: install was set 60m ago and is still there",
		"ERROR instance i-2: tags are not allowed in its metadata",
		"4 errors in the bucket my-bucket")
	var shown map[string]any
	if w.json("instance show i-1", &shown); shown["STAGE0_SCRIPTS_ORDER"] != "fix.sh,gone.sh" || shown["STAGE2_SCRIPTS"] != "fix.sh fix.sh" || shown["STAGE2_SCRIPTS_ORDER"] != nil {
		t.Errorf("a list with a mistake has no order: %v", shown)
	}

	// One line without "=" in the default stops every machine that boots without hold. It is easy to find.
	w.write(defaultFile, "STAGE1_IMAGE\n")
	broken := defaultFile + " line 1 is not KEY=value"
	w.refused("check", "ERROR "+defaultFile+": line 1 is not KEY=value")
	w.ok("instance list", "i-1", broken)
	w.ok("instance show i-2", "STAGE1_IMAGE=not read", "NEXT=stage0-fails", broken)
	w.refused("instance install i-2 --yes", broken)
	w.refused("definition set default --transition kexec", broken)

	w.Fail = func(call string) (int, string) {
		if call == "ec2:DescribeInstances" {
			return 403, "UnauthorizedOperation"
		}
		return 0, ""
	}
	w.refused("check", "WARNING EC2: the instances are not checked")
	w.write(defaultFile, "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\n")
	w.write("definitions/web/definition.env", "TRANSITION=kexec\n")
	if w.json("check", &r); r.Instances != nil {
		t.Errorf("INSTANCES is %v, want null", r.Instances)
	}

	w.Fail = nil
	w.write(defaultFile, "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\n")
	w.write("definitions/web/definition.env", "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\nTRANSITION=kexec\n")
	w.write("instances/i-1/definition.env", "")

	// Missing images fail only an install, so check warns and exits 0.
	delete(w.Instances, "i-2")
	w.write(defaultFile, "")
	w.write("definitions/web/definition.env", "")
	w.ok("check", "WARNING instance i-1", "no STAGE1_IMAGE and no STAGE2_IMAGE", "no errors in")
	w.Instances["i-4"] = fakeaws.New("web")
	w.ok("check", "WARNING instance i-4", "no STAGE1_IMAGE and no STAGE2_IMAGE", "no errors in")

	// One image without the other, and a missing script, are errors with exit 1, as on main.
	w.write("instances/i-1/definition.env", "STAGE2_IMAGE="+w.two+"\n")
	w.refused("check", "ERROR instance i-1", "no STAGE1_IMAGE")
	w.write("instances/i-1/definition.env", "STAGE1_IMAGE="+w.one+"\nSTAGE2_IMAGE="+w.two+"\nSTAGE2_SCRIPTS=gone.sh\n")
	w.refused("check", "ERROR instance i-1", "scripts/gone.sh does not exist")
}

// What NOW and NEXT say, from the files and the report.
func TestNowAndNext(t *testing.T) {
	start := time.Now()
	good := map[string]setting{"STAGE1_IMAGE": {"one", "x"}, "STAGE2_IMAGE": {"two", "x"}, "TRANSITION": {"switchroot", "x"}}
	scripts := maps.Clone(good)
	scripts["STAGE0_SCRIPTS"] = setting{"b,a", "x"}
	none := []string{"none"}
	for _, tt := range []struct {
		files, word string // the files in the order they were written, the report among them
		answer      answer
		now, next   string
	}{
		{"", "", answer{found: good}, nowUnknown, nextStage2},
		{"report", runs, answer{found: good}, nowRuns, nextStage2},
		{"report", left, answer{found: good}, nowLeft, nextStage2},
		{"hold report", stays, answer{found: good}, nowStays, nextHold},
		{"report hold", left, answer{found: good}, nowNotYet, nextHold}, // the reboot has not reached stage 0
		{"report install", left, answer{found: good}, nowNotYet, nextInstall},
		{"report install", stays, answer{found: good}, nowStays, nextInstall},
		{"install local", "", answer{found: good}, nowUnknown, nextStage2},
		{"install hold local", "", answer{broken: "b"}, nowUnknown, nextHold},
		{"install", "", answer{found: good, noInstall: none}, nowUnknown, nextFails},
		{"install", "", answer{found: good, noStage0: none}, nowUnknown, nextFails},
		{"local", "", answer{broken: "b"}, nowUnknown, nextFails},
		{"", "", answer{found: good, noInstall: none}, nowUnknown, nextStage2},
		{"report", stays, answer{found: good, noStage0: none}, nowStays, nextFails},
		{"report", left, answer{found: good, noStage0: none}, nowLeft, nextStage2}, // only stage 0 looks at the scripts
		{"report", left, answer{found: scripts}, nowLeft, nextStage2},
		{"report", stays, answer{found: scripts}, nowStays, nextScripts},
		{"report install", left, answer{found: scripts}, nowNotYet, nextScripts},
		{"report install", left, answer{found: scripts, noInstall: none}, nowNotYet, nextScripts}, // the first ones run
		{"report install", left, answer{found: scripts, noStage0: none}, nowNotYet, nextFails},
		{"install hold", "", answer{found: scripts}, nowUnknown, nextHold},
	} {
		m := machine{files: map[string]time.Time{}, answer: tt.answer, report: report{word: tt.word}}
		for n, name := range strings.Fields(tt.files) {
			m = m.with(name, true)
			m.files[name] = start.Add(time.Duration(n) * time.Second)
		}
		now, _ := m.now()
		if next, sentence := m.next(); now != tt.now || next != tt.next || sentence == "" {
			t.Errorf("files %q, report %q, %+v: %q and %q, want %q and %q", tt.files, tt.word, tt.answer, now, next, tt.now, tt.next)
		}
	}
	for _, bad := range []string{"", "\n", "x y", "2026 abc gone\n", "\x00\xff"} {
		if r := parseReport([]byte(bad)); r.word != "" {
			t.Errorf("the report %q is %+v", bad, r)
		}
	}
}

// The commands of the boot script, with the metadata service and the rights of the instance role.
func TestOnTheInstance(t *testing.T) {
	w := newWorld(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", "http://"+serve(t, fakeaws.Metadata("i-1", "web").ServeHTTP))
	journal = func(context.Context) ([]byte, error) { return []byte("line 1\nline 2\n"), nil }

	w.write("instances/i-1/install", "")
	w.write("scripts/fix.sh", "#!/bin/sh\n")
	w.ok("self show", "INSTANCE_ID=i-1\nHOLD=no\nLOCAL=no\nINSTALL=yes\n", "STAGE2_IMAGE="+w.two)
	// Stage 0 gets the scripts in the order in which they run. A mistake in a list keeps it from starting, except with hold.
	w.write("instances/i-1/definition.env", "STAGE0_SCRIPTS=50-b.sh,10-a.sh\nSTAGE2_SCRIPTS=2.sh,1.sh\n")
	w.ok("self show", "\nSTAGE0_SCRIPTS=10-a.sh,50-b.sh\nSTAGE2_SCRIPTS=1.sh,2.sh\n")
	for _, list := range []string{"STAGE0_SCRIPTS", "STAGE2_SCRIPTS"} {
		w.write("instances/i-1/definition.env", list+"=1.sh,,2.sh\n")
		w.refused("self show", "instances/i-1/definition.env: "+list+` is "1.sh,,2.sh": "" is not the name of a script`)
	}
	w.write("instances/i-1/hold", "")
	w.ok("self show", "HOLD=yes\n")
	w.ok("self get instances/i-1/hold")
	w.write("instances/i-1/definition.env", "")
	if got := w.ok("self get scripts/fix.sh"); got != "#!/bin/sh\n" {
		t.Errorf("self get is %q", got)
	}
	w.refused("self get scripts/gone.sh", "scripts/gone.sh does not exist")
	w.ok("self report stays")
	r := parseReport([]byte(w.bucket()["instances/i-1/report"]))
	if at, err := time.Parse(time.RFC3339, r.time); err != nil || time.Since(at) > time.Minute || r.word != stays || r.commit != "unknown" ||
		!slices.Equal(r.lines, []string{"line 1", "line 2"}) {
		t.Errorf("the report is %+v", r)
	}
	w.ok("self delete instances/i-1/install")
	w.has("instances/i-1/install", false)
	// The role has no other rights, and a machine never uses the commands of the operator.
	w.refused("self delete "+defaultFile, "AccessDenied")
	w.ok("lookup " + w.one + " " + w.two)
	w.refused("lookup "+w.one+" "+w.two+"x", w.two+"x")
	if err := run([]string{"lookup", w.one, always(t, http.StatusTooManyRequests) + "/x:1"}, nil); !errors.As(err, new(unreachableError)) {
		t.Errorf("a pull limit at the lookup is %v, want one that is tried again", err)
	}
	w.Fail = func(string) (int, string) { return 403, "AccessDenied" }
	w.refused("self show", "AccessDenied")
}

// A command for a large fleet may take long. Only its single calls have a limit.
func TestNoTimeLimit(t *testing.T) {
	newWorld(t)
	limited := true
	commands = append(commands, command{name: "test", run: func(ctx context.Context, _ *call) error { _, limited = ctx.Deadline(); return nil }})
	defer func() { commands = commands[:len(commands)-1] }()
	if err := run([]string{"test"}, nil); err != nil || limited {
		t.Errorf("a command of the operator has a time limit: %v (%v)", limited, err)
	}
}
