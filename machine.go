//go:build !stage1

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// answer is what the definition files give, and the mistakes in them.
type answer struct {
	found     map[string]setting
	broken    string   // the mistake that makes the lookup fail. Then each boot without hold ends in stage 0
	noStage0  []string // a list of scripts is not valid, or one of STAGE0_SCRIPTS is missing: stage 0 stays. Stage 1 does not look
	noInstall []string // an image or one of STAGE2_SCRIPTS is missing: an install stops before the first write
}

// lookupKeys is the lookup of the instance, for the operator: a mistake is part of the answer.
func (a *account) lookupKeys(ctx context.Context, ownKey, group string) (answer, error) {
	var w answer
	files, err := filesOf(ctx, a, ownKey, group)
	var wrong mistake
	if errors.As(err, &wrong) {
		w.broken = string(wrong)
		return w, nil
	}
	if err != nil {
		return w, err
	}
	w.found = settings(files)
	w.noInstall = present(noImage(w.found, files))
	for _, key := range scriptKeys {
		list := w.found[key]
		names, err := list.scripts(key)
		if err != nil {
			w.noStage0 = append(w.noStage0, err.Error())
		}
		for _, name := range names {
			_, there, err := a.get(ctx, scriptFile(name))
			if err != nil {
				return w, err
			}
			if there {
				continue
			}
			missing := fmt.Sprintf("%s has %s=%s, but %s does not exist", list.from, key, list.value, scriptFile(name))
			if key == "STAGE0_SCRIPTS" {
				w.noStage0 = append(w.noStage0, missing)
			} else {
				w.noInstall = append(w.noInstall, missing)
			}
		}
	}
	return w, nil
}

func (w answer) mistakes() []string {
	return slices.Concat(present(w.broken), w.noStage0, w.noInstall)
}

// present returns the strings that are not empty.
func present(all ...string) []string {
	return slices.DeleteFunc(all, func(s string) bool { return s == "" })
}

// machine is one instance as the operator sees it: what EC2 says, and what its folder in the bucket says.
type machine struct {
	id string
	instance
	known                bool                 // EC2 knows the instance
	files                map[string]time.Time // the files in instances/<id>/, and when each was written
	hold, local, install bool
	answer
	definition string // the definition it uses. Empty: its own file is broken
	report     report
}

// machineOf reads what the bucket says about one instance.
func (a *account) machineOf(ctx context.Context, id string, i instance, known bool, files map[string]time.Time) (machine, error) {
	if files == nil {
		files = map[string]time.Time{} // it has no folder yet
	}
	m := machine{id: id, instance: i, known: known, files: files}
	_, m.hold = files["hold"]
	_, m.local = files["local"]
	_, m.install = files["install"]
	own := instanceFile(id, "definition.env")
	if _, ok := files["definition.env"]; !ok {
		a.objects[own] = object{} // the listing says so already
	}
	if _, ok := files["report"]; ok {
		data, _, err := a.get(ctx, instanceFile(id, "report"))
		if err != nil {
			return m, err
		}
		m.report = parseReport(data)
	}
	var err error
	if m.answer, err = a.lookupKeys(ctx, own, i.group); err != nil {
		return m, err
	}
	m.definition, err = a.definitionOf(ctx, own, i.group)
	return m, err
}

// definitionOf names the definition that an instance uses: that of its file ownKey, or else that of
// its group-id tag if there is one with that name, or else the default.
func (a *account) definitionOf(ctx context.Context, ownKey, group string) (string, error) {
	own, _, err := readFile(ctx, a, ownKey)
	if errors.As(err, new(mistake)) {
		return "", nil
	}
	if err != nil || own.d["DEFINITION"] != "" {
		return own.d["DEFINITION"], err
	}
	if group != "" {
		if _, found, err := a.get(ctx, definitionFile(group)); found || err != nil {
			return group, err
		}
	}
	return "default", nil
}

// look reads the instances named on the command line, in that order.
func (a *account) look(ctx context.Context, ids []string) ([]machine, error) {
	known, err := a.instances(ctx, "instance-id", ids...)
	if err != nil {
		return nil, err
	}
	var machines []machine
	for _, id := range ids {
		entries, err := a.list(ctx, instanceFile(id, ""))
		if err != nil {
			return nil, err
		}
		i, ok := known[id]
		m, err := a.machineOf(ctx, id, i, ok, folders(entries)[id])
		if err != nil {
			return nil, err
		}
		machines = append(machines, m)
	}
	return machines, nil
}

// folders sorts a listing of instances/ by instance.
func folders(entries []entry) map[string]map[string]time.Time {
	found := map[string]map[string]time.Time{}
	for _, e := range entries {
		id, name, _ := strings.Cut(strings.TrimPrefix(e.key, "instances/"), "/")
		if found[id] == nil {
			found[id] = map[string]time.Time{}
		}
		found[id][name] = e.modified
	}
	return found
}

// blind says why the instance cannot read this bucket, and what to do. Empty: EC2 shows no reason.
func (a *account) blind(m machine) string {
	switch {
	case !m.live():
		return "it is " + m.state
	case m.instance.bucket == "":
		return "it has no tag " + bucketTag + ": add the tag, and reboot it"
	case m.instance.bucket != a.name:
		return "its tag " + bucketTag + " names another bucket, " + m.instance.bucket
	case !m.tags:
		return "tags are not allowed in its metadata: aws ec2 modify-instance-metadata-options --instance-id " + m.id +
			" --instance-metadata-tags enabled"
	case !m.profile:
		return "it has no instance profile, so no rights in S3"
	}
	return ""
}

// What now says about an instance.
const (
	nowUnknown = "unknown: no report"
	nowRuns    = "stage 0 runs"
	nowStays   = "stage 0 stays"
	nowLeft    = "left stage 0"
	nowNotYet  = "has not reached stage 0 yet"
)

// now says where the instance is, as far as its report tells, and since when. S3 gives all the times,
// so the clock of the instance does not matter. A hold or an install that is newer than the last
// "left" has not been seen by stage 0: without this an old "left" would look like a success.
func (m machine) now() (string, time.Time) {
	reported := m.files["report"]
	switch m.report.word {
	case runs:
		return nowRuns, reported
	case stays:
		return nowStays, reported
	case left:
		for _, file := range []string{"hold", "install"} {
			if m.files[file].After(reported) {
				return nowNotYet, m.files[file]
			}
		}
		return nowLeft, reported
	}
	return nowUnknown, time.Time{}
}

// The words for what the next boot does.
const (
	nextHold    = "hold"         // stage 0 stays and touches no disk
	nextInstall = "install"      // stage 0 wipes disk 1 and installs
	nextScripts = "scripts"      // stage 0 runs STAGE0_SCRIPTS. The bucket cannot tell if one of them calls the built-in flow
	nextStage2  = "stage2"       // stage 2 boots. The bucket cannot tell when stage 0 stays for what is on disk 0
	nextFails   = "stage0-fails" // stage 0 stays and says why
)

// next says what the next boot does: one of the words, and a sentence. The decisions are those of
// stage0.sh and stage1.sh. test/boot.sh compares the word with what the machine then does.
func (m machine) next() (word, sentence string) {
	installs := m.install && !m.local
	stage2 := "stage 2 boots by " + m.found["TRANSITION"].value
	if m.local {
		stage2 += " (local)"
	}
	if m.local && m.install {
		stage2 += ". install is left in S3"
	}
	now, _ := m.now()
	switch {
	case m.hold:
		return nextHold, "stage 0 stays in memory and touches no disk (hold)"
	case m.broken != "":
		return nextFails, "stage 0 stays and says why: " + m.broken
	case !installs && (now == nowLeft || now == nowNotYet):
		return nextStage2, stage2 // stage 0 does not run
	case len(m.noStage0) > 0:
		return nextFails, "stage 0 stays and writes nothing: " + strings.Join(m.noStage0, "; ")
	}
	// What the built-in flow of stage 0 does.
	switch {
	case installs && len(m.noInstall) > 0:
		word, sentence = nextFails, "stays and writes nothing: "+strings.Join(m.noInstall, "; ")
	case installs:
		word, sentence = nextInstall, "wipes disk 1, installs "+m.found["STAGE2_IMAGE"].value+" with stage 1 "+
			m.found["STAGE1_IMAGE"].value+", and "+stage2
	default:
		word, sentence = nextStage2, "boots stage 1, and "+stage2+
			". Stage 0 stays when disk 0 has no stage 1, and once to say why stage 1 failed"
	}
	if names, _ := m.found["STAGE0_SCRIPTS"].scripts(""); names != nil {
		return nextScripts, "stage 0 runs " + strings.Join(names, ", ") + ", and stays when none of them calls the built-in flow. The flow " + sentence
	}
	return word, "stage 0 " + sentence
}

// pendingInstallReboot says why reboot, clear-hold --reboot and clear-local --reboot must stop.
// hold --reboot and local --reboot may still reboot: they do not install.
func pendingInstallReboot(m machine) string {
	word, _ := m.next()
	goOn := "To go on with the install: ec2-install-boot instance install " + m.id + " --reboot. To cancel it: ec2-install-boot instance clear-install " + m.id
	if m.wipes() {
		return "a pending install, set " + age(m.files["install"]) + " ago, would wipe disk 1 at the next boot. " + goOn
	}
	if word == nextFails {
		if p := strings.Join(m.mistakes(), "; "); p != "" {
			return "install is set, but stage 0 cannot install yet: " + p + ". " + goOn
		}
	}
	return "install is set in S3. Only instance install --reboot goes on with it; instance hold --reboot and instance local --reboot reboot without installing. " + goOn
}

// wipes says if the next boot can wipe disk 1. With STAGE0_SCRIPTS that is up to the scripts.
func (m machine) wipes() bool {
	word, _ := m.next()
	return word == nextInstall || word == nextScripts && m.install && !m.local && len(m.noInstall) == 0
}

// with is the machine after a file is set or removed.
func (m machine) with(file string, set bool) machine {
	switch file {
	case "hold":
		m.hold = set
	case "local":
		m.local = set
	case "install":
		m.install = set
	}
	return m
}

// problems is everything that keeps the instance from doing what the files ask for.
func (a *account) problems(m machine) []string {
	if !m.known {
		return m.mistakes()
	}
	return append(present(a.blind(m)), m.mistakes()...)
}

// mixedPair warns about a stage 1 and a stage 2 that are not set in the same place. Empty: they are.
func mixedPair(found map[string]setting) string {
	one, two := found["STAGE1_IMAGE"], found["STAGE2_IMAGE"]
	if found["TRANSITION"].value != "switchroot" || one.value == "" || two.value == "" || one.from == two.from {
		return ""
	}
	return fmt.Sprintf("STAGE1_IMAGE comes from %s and STAGE2_IMAGE from %s: with switchroot stage 2 runs on the kernel of stage 1, "+
		"so set both in one place, from the same build", one.from, two.from)
}
