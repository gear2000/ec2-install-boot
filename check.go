//go:build !stage1

package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// finding is one line of check. An error keeps an instance from booting or installing as asked.
type finding struct {
	Level   string `json:"LEVEL"` // ERROR or WARNING
	Object  string `json:"OBJECT"`
	Problem string `json:"PROBLEM"`
}

// lateInstall is the age at which an install that is still there means a failure: stage 0 deletes it
// when it is done.
const lateInstall = 15 * time.Minute

// check reads everything and goes on after a mistake, so that one run shows them all.
func check(ctx context.Context, c *call) error {
	var all []finding
	seen := map[finding]bool{}
	find := func(level, object, problem string) {
		if f := (finding{level, object, problem}); problem != "" && !seen[f] {
			seen[f] = true
			all = append(all, f)
		}
	}

	entries, err := c.list(ctx, "")
	if err != nil {
		return err
	}
	for _, e := range entries {
		parts := strings.Split(e.key, "/")
		switch {
		case len(parts) == 3 && parts[2] == "definition.env" && (parts[0] == "definitions" || parts[0] == "instances" && validID.MatchString(parts[1])):
			if err := c.checkFile(ctx, e.key, find); err != nil {
				return err
			}
		case len(parts) == 2 && parts[0] == "scripts":
		case len(parts) == 3 && parts[0] == "instances" && validID.MatchString(parts[1]) &&
			slices.Contains([]string{"hold", "local", "install", "report"}, parts[2]):
		default:
			find("WARNING", e.key, "nothing reads an object with this name. Delete it, or give it the right name")
		}
	}

	// What an instance with only this definition would do.
	names, err := c.names(ctx, "definitions")
	if err != nil {
		return err
	}
	for _, name := range names {
		w, err := c.lookupKeys(ctx, definitionFile(name), "")
		if err != nil {
			return err
		}
		c.checkAnswer(ctx, "definition "+name, w, find)
	}

	machines, ec2Err := c.fleet(ctx)
	for _, m := range machines {
		object := "instance " + m.label()
		if !m.known || !m.live() {
			find("WARNING", object, "it is gone, and its folder is still there. ec2-install-boot instance forget "+m.id)
			continue
		}
		find("ERROR", object, c.blind(m))
		if m.definition == "default" && m.group != "default" && m.group != "" && !slices.Contains(names, m.group) {
			find("WARNING", object, fmt.Sprintf("its tag %s is %s, but there is no definition with that name, so it uses default", groupTag, m.group))
		}
		if set, ok := m.files["install"]; ok && m.state == "running" && time.Since(set) > lateInstall {
			now, _ := m.now()
			find("WARNING", object, fmt.Sprintf("install was set %s ago and is still there (%s). Its next boot: ec2-install-boot instance show %s", age(set), now, m.id))
		}
		c.checkAnswer(ctx, object, m.answer, find)
	}

	if ec2Err != nil {
		find("WARNING", "EC2", "the instances are not checked: "+ec2Err.Error())
	}
	slices.SortStableFunc(all, func(a, b finding) int { return strings.Compare(a.Level, b.Level) })
	if c.json {
		var read any = len(machines)
		if ec2Err != nil {
			read = nil
		}
		if err := c.print(record{{"INSTANCES", read}, {"FINDINGS", append([]finding{}, all...)}}); err != nil {
			return err
		}
	} else {
		for _, f := range all {
			c.say("%s %s: %s", f.Level, f.Object, f.Problem)
		}
	}
	mistakes := 0
	for _, f := range all {
		if f.Level == "ERROR" {
			mistakes++
		}
	}
	if mistakes > 0 {
		return fmt.Errorf("%d errors in the bucket %s", mistakes, c.name)
	}
	if !c.json {
		c.say("no errors in %d definitions and %d instances", len(names), len(machines))
	}
	return nil
}

// checkFile checks the lines of one definition.env.
func (c *call) checkFile(ctx context.Context, key string, find func(level, object, problem string)) error {
	data, _, err := c.get(ctx, key)
	if err != nil {
		return err
	}
	_, err = parseDefinition(key, data, func(w string) { find("WARNING", key, strings.TrimPrefix(w, key+" ")) })
	if err != nil {
		find("ERROR", key, strings.TrimPrefix(strings.TrimPrefix(err.Error(), key), " "))
	}
	return nil
}

// checkAnswer checks what the lookup gives, and asks the registries for the images.
func (c *call) checkAnswer(ctx context.Context, object string, w answer, find func(level, object, problem string)) {
	for _, m := range slices.Concat(present(w.broken), w.noStage0) {
		find("ERROR", object, m)
	}
	for _, m := range w.noInstall {
		// Only "no image at all" is a warning: it fails an install, which nobody asked for yet.
		// A missing script, or one image without the other, is a mistake as on main.
		if strings.HasPrefix(m, "no STAGE1_IMAGE and no STAGE2_IMAGE") {
			find("WARNING", object, m)
		} else {
			find("ERROR", object, m)
		}
	}
	find("WARNING", object, mixedPair(w.found))
	for _, key := range []string{"STAGE1_IMAGE", "STAGE2_IMAGE"} {
		if s := w.found[key]; s.value != "" {
			v := c.judge(ctx, s.value)
			find("ERROR", s.from, v.missing)
			if v.unchecked != "" {
				find("WARNING", s.from, "not checked: "+v.unchecked)
			}
		}
	}
}
