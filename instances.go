//go:build !stage1

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
)

// fleet reads all instances of this bucket: those whose tag names it, and those with a folder in it.
func (a *account) fleet(ctx context.Context) ([]machine, error) {
	known, err := a.instances(ctx, "tag-key", bucketTag)
	if err != nil {
		return nil, err
	}
	entries, err := a.list(ctx, "instances/")
	if err != nil {
		return nil, err
	}
	byID := folders(entries)
	var untagged []string
	for id := range byID {
		if _, ok := known[id]; !ok && validID.MatchString(id) {
			untagged = append(untagged, id)
		}
	}
	more, err := a.instances(ctx, "instance-id", untagged...)
	if err != nil {
		return nil, err
	}
	maps.Copy(known, more)
	for id, i := range known {
		if i.bucket == a.name && i.live() && byID[id] == nil {
			byID[id] = nil // no folder: everything comes from its group-id tag or the default
		}
	}
	// ponytail: one read after the other. A fleet of hundreds would want a few at a time.
	var machines []machine
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		if !validID.MatchString(id) {
			continue // check names it
		}
		i, ok := known[id]
		m, err := a.machineOf(ctx, id, i, ok, byID[id])
		if err != nil {
			return nil, err
		}
		machines = append(machines, m)
	}
	return machines, nil
}

// uses says if the instance can boot again and reads its definition from this bucket.
func (a *account) uses(m machine) bool {
	return m.known && m.live() && (m.instance.bucket == a.name || m.instance.bucket == "")
}

func instanceList(ctx context.Context, c *call) error {
	if c.definition != "" {
		if _, found, err := c.get(ctx, definitionFile(c.definition)); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("%s does not exist", definitionFile(c.definition))
		}
	}
	machines, err := c.fleet(ctx)
	if err != nil {
		return err
	}
	var pings map[string]ping
	if !c.ids {
		if pings, err = c.pings(ctx, ""); err != nil {
			log.Printf("SSM is not read, which needs the right ssm:DescribeInstanceInformation: %v", err)
		}
	}
	var rows []record
	for _, m := range machines {
		if (c.definition != "" || c.ids) && !c.uses(m) {
			continue
		}
		if c.definition != "" && m.definition == "" {
			log.Printf("%s is left out, because its definition is not known: %s", m.id, m.broken)
		}
		if c.definition != "" && m.definition != c.definition {
			continue
		}
		if c.ids {
			if m.state == "running" {
				c.say("%s", m.id)
			}
			continue
		}
		state := m.state
		if !m.known {
			state = "gone"
		}
		files := map[string]time.Time{}
		for _, name := range []string{"hold", "local", "install"} {
			if t, ok := m.files[name]; ok {
				files[name] = t
			}
		}
		now, since := m.now()
		rows = append(rows, append(record{{"INSTANCE_ID", m.id}, {"NAME", m.name}, {"EC2_STATE", state}, {"DEFINITION", orNil(m.definition)},
			{"FILES", files}, {"NOW", now}, {"NOW_SINCE", since}}, append(ssmFields(pings, m.id), field{"PROBLEM", c.problems(m)})...))
	}
	if c.ids {
		return nil
	}
	return c.printTable(rows)
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ssmFields(pings map[string]ping, id string) record {
	if pings == nil {
		return record{{"SSM", nil}, {"SSM_LAST_PING", nil}}
	}
	p, ok := pings[id]
	if !ok {
		p.status = "not registered"
	}
	return record{{"SSM", p.status}, {"SSM_LAST_PING", p.last}}
}

// fields are the keys, each with the file it comes from, and the order in which scripts run. With a broken file none
// of them is known, and a list that is not valid has no order.
func (w answer) fields() record {
	var r record
	for _, key := range keys[1:] {
		if w.broken != "" {
			r = append(r, field{key, nil}, field{key + "_FROM", nil})
		} else {
			r = append(r, field{key, w.found[key].value}, field{key + "_FROM", w.found[key].from})
		}
		if slices.Contains(scriptKeys, key) {
			order := field{key + "_ORDER", nil}
			if names, err := w.found[key].scripts(key); err == nil && w.broken == "" {
				order.value = strings.Join(names, ",")
			}
			r = append(r, order)
		}
	}
	return r
}

func instanceShow(ctx context.Context, c *call) error {
	machines, err := c.look(ctx, c.args)
	if err != nil {
		return err
	}
	m := machines[0]
	if !m.known {
		return errors.New(unknownInstance(m.id))
	}
	pings, err := c.pings(ctx, m.id)
	if err != nil {
		log.Printf("SSM is not read, which needs the right ssm:DescribeInstanceInformation: %v", err)
	}
	now, since := m.now()
	r := record{{"INSTANCE_ID", m.id}, {"NAME", m.name}, {"EC2_STATE", m.state}, {"GROUP_ID", m.group},
		{"NOW", now}, {"NOW_SINCE", since}}
	r = append(r, ssmFields(pings, m.id)...)
	r = append(r, field{"HOLD", m.hold}, field{"HOLD_SINCE", m.files["hold"]}, field{"LOCAL", m.local}, field{"LOCAL_SINCE", m.files["local"]},
		field{"INSTALL", m.install}, field{"INSTALL_SINCE", m.files["install"]}, field{"DEFINITION", orNil(m.definition)})
	r = append(r, m.fields()...)
	word, sentence := m.next()
	return c.print(append(r, field{"PROBLEM", strings.Join(c.problems(m), "; ")}, field{"WARNING", mixedPair(m.found)},
		field{"NEXT", word}, field{"NEXT_BOOT", sentence},
		field{"STAGE0_COMMIT", m.report.commit}, field{"REPORT", append([]string{}, m.report.lines...)}))
}

func unknownInstance(id string) string {
	return "EC2 does not know " + id + " in this region. If it is gone, remove its folder: ec2-install-boot instance forget " + id
}

// label is how the lines of the output name an instance.
func (m machine) label() string {
	if m.name == "" {
		return m.id
	}
	return m.id + " (" + m.name + ")"
}

// safer runs hold, local and clear-install. They make an instance safer, so they write first and look
// afterwards: nothing stops the write, only the reboot can be left out.
func safer(name string, set bool) func(context.Context, *call) error {
	return func(ctx context.Context, c *call) error {
		var failed error
		held := map[string]bool{}
		for _, id := range c.args {
			var err error
			if set {
				// A file that is there already stays, with its age.
				if err = c.put(ctx, instanceFile(id, name), nil, &object{}); errors.As(err, new(changedError)) {
					held[id], err = name == "hold", nil
				}
			} else {
				err = c.delete(ctx, instanceFile(id, name))
			}
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
			}
		}
		if failed != nil {
			return fmt.Errorf("not every file was written, and nothing was rebooted:\n%w", failed)
		}
		done := name + " is set, from the next boot on"
		if !set {
			done = name + " is removed, from the next boot on. An install that runs now goes on"
		}

		machines, err := c.look(ctx, c.args)
		if err != nil {
			for _, id := range c.args {
				c.say("%s: %s. Next boot: not read", id, done)
			}
			if !c.reboot {
				log.Print(err)
				return nil
			}
			return fmt.Errorf("the files are written, but nothing was rebooted: %w", err)
		}
		var why []string // why nothing is rebooted
		passable := true // "yes" does not pass a machine that cannot be rebooted
		noEffect := false
		for _, m := range machines {
			if !m.known {
				c.say("%s: %s, but %s: this has no effect on that machine", m.label(), done, "EC2 does not know it")
				noEffect = true
			} else if b := c.blind(m); b != "" {
				c.say("%s: %s, but %s: this has no effect on that machine", m.label(), done, b)
				noEffect = true
			} else {
				_, sentence := m.next()
				c.say("%s: %s. Next boot: %s", m.label(), done, sentence)
				if c.reboot && m.state != "running" {
					why, passable = append(why, m.label()+" is "+m.state), false
				} else if c.reboot && !c.yes && (held[m.id] || name != "hold" && m.hold) {
					why = append(why, m.label()+" was on hold already, since "+m.files["hold"].UTC().Format(time.RFC3339)+": somebody may be at work on it")
				}
			}
		}
		if noEffect {
			return refusal{msg: "the files are written, but not every instance reads them. Nothing was rebooted"}
		}
		if !c.reboot {
			return nil
		}
		if len(machines) > 1 && !c.yes {
			why = append(why, fmt.Sprintf("it would reboot %d instances", len(machines)))
		}
		if why != nil {
			return refusal{yes: passable, msg: fmt.Sprintf("the files are written, but nothing was rebooted: %s.\nTo reboot after a warning: %s --yes", strings.Join(why, "; "), c.typed)}
		}
		if err := c.reboot1by1(ctx, machines, func(machine) error { return nil }, done); err != nil {
			return err
		}
		return nil
	}
}

// reboot1by1 checks the right to reboot, then writes and reboots one instance after the other, so that
// a failure in the middle leaves the rest as they were.
func (c *call) reboot1by1(ctx context.Context, machines []machine, write func(machine) error, done string) error {
	var ids []string
	for _, m := range machines {
		ids = append(ids, m.id)
	}
	if c.reboot {
		if err := c.account.reboot(ctx, true, ids...); err != nil {
			return fmt.Errorf("nothing was rebooted: %w", err)
		}
	}
	for i, m := range machines {
		err := write(m)
		if err == nil && c.reboot {
			if err = c.account.reboot(ctx, false, m.id); err != nil && done == "install is set" {
				err = fmt.Errorf("install is set and %s was NOT rebooted: its next reboot, whoever makes it, wipes disk 1. To cancel: "+
					"ec2-install-boot instance clear-install %s\n%w", m.id, m.id, err)
			} else if err == nil {
				c.say("%s: rebooted", m.label())
			}
		}
		if err != nil {
			if rest := ids[i+1:]; len(rest) > 0 {
				err = fmt.Errorf("%w\nNot done: %s", err, strings.Join(rest, " "))
			}
			return err
		}
	}
	return nil
}

// riskier runs install, clear-hold, clear-local and reboot. Each can wipe a disk or stop a machine,
// so they check every instance before the first write. Without a file it is only a reboot.
func riskier(name string, set bool) func(context.Context, *call) error {
	return func(ctx context.Context, c *call) error {
		if name == "" {
			c.reboot = true
		}
		machines, err := c.look(ctx, c.args)
		if err != nil {
			return fmt.Errorf("nothing was written: %w", err)
		}
		var refused, cautions []string
		for i, m := range machines {
			after := m.with(name, set)
			refuse := func(why string) { refused = append(refused, m.label()+": "+why) }
			caution := func(why string) { cautions = append(cautions, m.label()+": "+why) }
			switch {
			case !m.known:
				refuse(unknownInstance(m.id))
				continue
			case c.reboot && m.state != "running":
				refuse("it is " + m.state + ", so it cannot be rebooted")
			}
			// It does not read this bucket, so what its next boot does cannot be seen here.
			if b := c.blind(m); b != "" {
				refuse(b)
			}
			if name == "install" {
				for _, p := range m.mistakes() {
					refuse(p)
				}
				for _, key := range []string{"STAGE1_IMAGE", "STAGE2_IMAGE"} {
					if image := m.found[key].value; image != "" && m.broken == "" {
						v := c.judge(ctx, image)
						if v.missing != "" {
							refuse(v.missing)
						} else if v.unchecked != "" {
							c.say("%s: not checked: %s", m.label(), v.unchecked)
						}
					}
				}
				if w := mixedPair(m.found); w != "" {
					c.say("%s: warning: %s", m.label(), w)
				}
				if len(m.volumes) > 2 {
					c.say("%s: it has the volumes %s. Their labels cannot be seen from here: stage 0 installs on the one labelled TARGET_ROOT, "+
						"or else on a blank one", m.label(), strings.Join(m.volumes, ", "))
				}
				if m.hold || m.local {
					file := "hold"
					if !m.hold {
						file = "local"
					}
					caution(file + " is set, so nothing will be installed until: ec2-install-boot instance clear-" + file + " " + m.id)
				}
			} else if c.reboot && m.install {
				refuse(pendingInstallReboot(m))
			} else if after.wipes() {
				caution("a pending install, set " + age(m.files["install"]) + " ago, would wipe disk 1 at the next boot. To cancel it: " +
					"ec2-install-boot instance clear-install " + m.id)
			}
			if c.reboot && m.hold && name != "hold" && name != "install" {
				caution("it is on hold since " + m.files["hold"].UTC().Format(time.RFC3339) + ": somebody may be at work on it")
			}
			machines[i] = after
		}
		if refused != nil {
			return refusal{msg: "nothing was written:\n" + strings.Join(refused, "\n")}
		}
		if len(machines) > 1 && (c.reboot || name == "install") {
			cautions = append(cautions, fmt.Sprintf("this is for %d instances", len(machines)))
		}
		if cautions != nil && !c.yes {
			var rows []record
			for _, m := range machines {
				_, sentence := m.next()
				rows = append(rows, record{{"INSTANCE_ID", m.id}, {"NAME", m.name}, {"EC2_STATE", m.state}, {"DEFINITION", m.definition}, {"NEXT_BOOT", sentence}})
			}
			if err := c.printTable(rows); err != nil {
				return err
			}
			return refusal{yes: true, msg: fmt.Sprintf("nothing was written:\n%s\nTo go on: %s --yes", strings.Join(cautions, "\n"), c.typed)}
		}
		done := name + " is set"
		if !set {
			done = name + " is removed"
		}
		return c.reboot1by1(ctx, machines, func(m machine) error {
			var err error
			switch {
			case name == "":
				done = "nothing is written"
			case set:
				err = c.put(ctx, instanceFile(m.id, name), nil, nil)
			default:
				err = c.delete(ctx, instanceFile(m.id, name))
			}
			if err == nil {
				_, sentence := m.next()
				c.say("%s: %s. Next boot: %s", m.label(), done, sentence)
			}
			return err
		}, done)
	}
}

func instanceSet(ctx context.Context, c *call) error {
	machines, err := c.look(ctx, c.args)
	if err != nil {
		return fmt.Errorf("nothing was written: %w", err)
	}
	if err := c.checkKeys(ctx, c.given); err != nil {
		return err
	}
	// Every file is read and checked before the first is written.
	edits := make([]edit, len(machines))
	for i, m := range machines {
		if !m.known {
			return errors.New("nothing was written: " + unknownInstance(m.id))
		}
		if edits[i], err = c.edit(ctx, instanceFile(m.id, "definition.env")); err != nil {
			return fmt.Errorf("nothing was written: %w", err)
		}
	}
	for i, m := range machines {
		if err := c.put(ctx, edits[i].key, []byte(edits[i].d.String()), &edits[i].old); err != nil {
			if rest := c.args[i+1:]; len(rest) > 0 {
				err = fmt.Errorf("%w\nNot done: %s", err, strings.Join(rest, " "))
			}
			return err
		}
		m.files["definition.env"] = time.Now()
		if m, err = c.machineOf(ctx, m.id, m.instance, true, m.files); err != nil {
			return err
		}
		for _, change := range edits[i].changes {
			c.say("%s: %s", m.label(), change)
		}
		for _, p := range append(c.problems(m), present(mixedPair(m.found))...) {
			c.say("%s: warning: %s", m.label(), p)
		}
		_, sentence := m.next()
		c.say("%s: Next boot: %s", m.label(), sentence)
	}
	return nil
}

// instanceForget deletes install first and hold last: if it stops in the middle, or the instance boots
// just then, a held instance never installs. A hold does not hold an instance whose tag names another
// bucket, or none.
func instanceForget(ctx context.Context, c *call) error {
	machines, err := c.look(ctx, c.args)
	if err != nil {
		return fmt.Errorf("nothing was deleted: %w", err)
	}
	for _, m := range machines {
		if m.known && m.live() && m.instance.bucket == c.name && (m.hold || m.install) {
			return refusal{msg: fmt.Sprintf("nothing was deleted: %s is %s and has hold or install. Run clear-install and clear-hold first", m.label(), m.state)}
		}
	}
	for _, m := range machines {
		order := map[string]int{"install": -1, "hold": 1}
		names := slices.SortedFunc(maps.Keys(m.files), func(a, b string) int {
			return (order[a]-order[b])*2 + strings.Compare(a, b)
		})
		for _, name := range names {
			if err := c.delete(ctx, instanceFile(m.id, name)); err != nil {
				return err
			}
		}
		c.say("%s: deleted %d files: %s", m.label(), len(names), strings.Join(names, " "))
	}
	return nil
}
