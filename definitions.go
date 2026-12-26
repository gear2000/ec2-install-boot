//go:build !stage1

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// edit is a definition.env with the keys of the command line in it, over the version that was read.
type edit struct {
	key     string
	old     object
	d       definition
	changes []string // "STAGE2_IMAGE old -> new", so that the way back is on the screen
}

// edit reads the file key and sets the given keys. An empty value removes a key, the others stay.
func (c *call) edit(ctx context.Context, key string) (edit, error) {
	e := edit{key: key}
	var err error
	if e.old, err = c.read(ctx, key); err != nil {
		return e, err
	}
	if e.d, err = parseDefinition(key, e.old.data, warnOnce); err != nil {
		return e, fmt.Errorf("%w. Fix the file by hand first", err)
	}
	for _, k := range keys {
		value, given := c.given[k]
		if !given {
			continue
		}
		before, after := cmp.Or(e.d[k], "(not set)"), cmp.Or(value, "(not set)")
		if before == after {
			e.changes = append(e.changes, k+" stays "+after)
		} else {
			e.changes = append(e.changes, k+" "+before+" -> "+after)
		}
		e.d[k] = value
	}
	// The result is read back the way the instance reads it.
	_, err = parseDefinition(key, []byte(e.d.String()), warnOnce)
	return e, err
}

// checkKeys refuses values that an instance could not use.
func (c *call) checkKeys(ctx context.Context, given map[string]string) error {
	for _, key := range keys {
		value := given[key]
		if value == "" {
			continue
		}
		switch key {
		case "STAGE1_IMAGE", "STAGE2_IMAGE":
			if _, err := name.ParseReference(value); err != nil {
				return fmt.Errorf("--%s: %w", flagOf(key), err)
			}
		case "DEFINITION":
			if !validName.MatchString(value) {
				return fmt.Errorf("--%s: %q is not a valid name", flagOf(key), value)
			}
			if _, found, err := c.get(ctx, definitionFile(value)); err != nil {
				return err
			} else if !found {
				return fmt.Errorf("--%s: %s does not exist. ec2-install-boot definition list shows what there is", flagOf(key), definitionFile(value))
			}
		case "STAGE0_SCRIPTS", "STAGE2_SCRIPTS":
			names, err := scriptsOf(value)
			if err != nil {
				return fmt.Errorf("--%s: %w", flagOf(key), err)
			}
			for _, name := range names {
				if _, found, err := c.get(ctx, scriptFile(name)); err != nil {
					return err
				} else if !found {
					return fmt.Errorf("--%s: %s does not exist. ec2-install-boot script list shows what there is", flagOf(key), scriptFile(name))
				}
			}
		}
	}
	return nil
}

// scriptKeys are the keys that list scripts.
var scriptKeys = []string{"STAGE0_SCRIPTS", "STAGE2_SCRIPTS"}

// scriptsOf returns the names in a list of scripts in the order in which the scripts run: in byte order, each one once.
func scriptsOf(list string) ([]string, error) {
	if list == "" {
		return nil, nil
	}
	names := strings.Split(list, ",")
	for _, name := range names {
		if !validName.MatchString(name) {
			return nil, fmt.Errorf("%q is not the name of a script. The form is 10-one.sh,20-two.sh, with no spaces", name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// scripts is scriptsOf for the key of a file. A mistake names both.
func (s setting) scripts(key string) ([]string, error) {
	names, err := scriptsOf(s.value)
	if err != nil {
		err = mistakef("%s: %s is %q: %v", s.from, key, s.value, err)
	}
	return names, err
}

func init() {
	sortScripts = func(found map[string]setting) error {
		for _, key := range scriptKeys {
			names, err := found[key].scripts(key)
			if err != nil {
				return err
			}
			if names != nil {
				found[key] = setting{strings.Join(names, ","), found[key].from}
			}
		}
		return nil
	}
}

func definitionList(ctx context.Context, c *call) error { return c.printNames(ctx, "definitions") }
func scriptList(ctx context.Context, c *call) error     { return c.printNames(ctx, "scripts") }

func (c *call) printNames(ctx context.Context, folder string) error {
	names, err := c.names(ctx, folder)
	if err != nil {
		return err
	}
	if c.json {
		return c.printJSON(append([]string{}, names...))
	}
	for _, name := range names {
		c.say("%s", name)
	}
	return nil
}

func definitionShow(ctx context.Context, c *call) error {
	key := definitionFile(c.args[0])
	if _, found, err := c.get(ctx, key); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("%s does not exist", key)
	}
	w, err := c.lookupKeys(ctx, key, "")
	if err != nil {
		return err
	}
	r := append(record{{"DEFINITION", c.args[0]}}, w.fields()...)
	return c.print(append(r, field{"PROBLEM", strings.Join(w.mistakes(), "; ")}, field{"WARNING", mixedPair(w.found)}))
}

func definitionCreate(ctx context.Context, c *call) error {
	return c.writeDefinition(ctx, func(there bool) error {
		if there {
			return fmt.Errorf("%s exists. To change it: ec2-install-boot definition set %s", definitionFile(c.args[0]), c.args[0])
		}
		return nil
	})
}

func definitionSet(ctx context.Context, c *call) error {
	return c.writeDefinition(ctx, func(there bool) error {
		if !there {
			return fmt.Errorf("%s does not exist. To make it: ec2-install-boot definition create %s", definitionFile(c.args[0]), c.args[0])
		}
		return nil
	})
}

func (c *call) writeDefinition(ctx context.Context, refuse func(there bool) error) error {
	e, err := c.edit(ctx, definitionFile(c.args[0]))
	if err == nil {
		err = refuse(e.old.found)
	}
	if err == nil {
		err = c.checkKeys(ctx, c.given)
	}
	if err == nil {
		err = c.put(ctx, e.key, []byte(e.d.String()), &e.old)
	}
	if err != nil {
		return err
	}
	for _, change := range e.changes {
		key, _, _ := strings.Cut(change, " ")
		when := map[string]string{"STAGE0_SCRIPTS": "the next boot of stage 0", "TRANSITION": "the next boot"}[key]
		if when == "" {
			when = "the next install"
		}
		c.say("%s: %s, from %s of each instance that uses it", c.args[0], change, when)
	}
	w, err := c.lookupKeys(ctx, e.key, "")
	for _, p := range append(w.mistakes(), present(mixedPair(w.found))...) {
		c.say("%s: warning: %s", c.args[0], p)
	}
	return err
}

func definitionDelete(ctx context.Context, c *call) error {
	name := c.args[0]
	if _, found, err := c.get(ctx, definitionFile(name)); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("%s does not exist", definitionFile(name))
	}
	machines, err := c.fleet(ctx)
	if err != nil {
		return fmt.Errorf("nothing was deleted: %w", err)
	}
	var users []string
	for _, m := range machines {
		// Every lookup reads the default. An instance with a broken file could use any definition.
		if c.uses(m) && (m.definition == name || m.definition == "" || name == "default") {
			users = append(users, m.label())
		}
	}
	if users != nil {
		return fmt.Errorf("nothing was deleted: definition %s is in use by %s.\nGive them another one first: "+
			"ec2-install-boot instance set ID... --definition OTHER", name, strings.Join(users, ", "))
	}
	entries, err := c.list(ctx, "definitions/"+name+"/")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := c.delete(ctx, e.key); err != nil {
			return err
		}
	}
	c.say("%s: deleted", name)
	return nil
}

// scriptUsers returns the files that name the script. A broken file could name it too, so it is an error.
func (a *account) scriptUsers(ctx context.Context, script string) (users []string, broken error, err error) {
	for _, folder := range []string{"definitions/", "instances/"} {
		entries, err := a.list(ctx, folder)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.key, "/definition.env") {
				continue
			}
			f, _, err := readFile(ctx, a, e.key)
			if errors.As(err, new(mistake)) {
				broken = errors.Join(broken, err)
			} else if err != nil {
				return nil, nil, err
			}
			for _, key := range scriptKeys {
				// Also in a list that is not valid: a character that no name has ends a name.
				names := strings.FieldsFunc(f.d[key], func(r rune) bool { return !validName.MatchString("x" + string(r)) })
				if slices.Contains(names, script) {
					users = append(users, e.key+" ("+key+")")
				}
			}
		}
	}
	return users, broken, nil
}

func scriptShow(ctx context.Context, c *call) error {
	data, found, err := c.get(ctx, scriptFile(c.args[0]))
	if err == nil && !found {
		err = fmt.Errorf("%s does not exist", scriptFile(c.args[0]))
	}
	if err != nil {
		return err
	}
	_, err = c.out.Write(data)
	return err
}

func scriptSet(ctx context.Context, c *call) error {
	data, err := os.ReadFile(c.args[1])
	if err != nil {
		return err
	}
	return scriptUpload(ctx, c, c.args[0], data, c.args[1])
}

// scriptUpload writes scripts/NAME from data. label is the name in mistakes about empty content or line ends.
func scriptUpload(ctx context.Context, c *call, script string, data []byte, label string) error {
	key := scriptFile(script)
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("%s is empty", label)
	}
	if first, _, _ := bytes.Cut(data, []byte("\n")); bytes.ContainsRune(first, '\r') {
		return fmt.Errorf("%s has Windows line ends, so stage 0 could not run it", label)
	}
	old, err := c.read(ctx, key)
	if err != nil {
		return err
	}
	if old.found && bytes.Equal(old.data, data) {
		c.say("%s: it has this content already", script)
		return nil
	}
	users, broken, err := c.scriptUsers(ctx, script)
	if err != nil {
		return err
	}
	if broken != nil {
		c.say("%s: these files cannot be read, and may name it too: %v", script, broken)
	}
	if old.found && !c.yes {
		return fmt.Errorf("nothing was written: %s has other content, and is named by: %s.\n"+
			"It runs as root on the machines. To see it: ec2-install-boot script show %s\nTo replace it: %s --yes",
			key, cmp.Or(strings.Join(users, ", "), "no file"), script, c.typed)
	}
	if err := c.put(ctx, key, data, &old); err != nil {
		return err
	}
	c.say("%s: written to %s. It is named by: %s", script, key, cmp.Or(strings.Join(users, ", "), "no file"))
	c.say("%s: stage 0 runs this version from its next boot on. Stage 2 gets it only at the next install of a machine", script)
	return nil
}

// scriptUploadFromAPI is scriptUpload with a typed line for --yes in refusals.
func scriptUploadFromAPI(ctx context.Context, c *call, script string, data []byte) error {
	c.typed = "ec2-install-boot script set " + script + " -"
	return scriptUpload(ctx, c, script, data, "the body")
}

func scriptDelete(ctx context.Context, c *call) error {
	script, key := c.args[0], scriptFile(c.args[0])
	if _, found, err := c.get(ctx, key); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("%s does not exist", key)
	}
	users, broken, err := c.scriptUsers(ctx, script)
	if err != nil {
		return err
	}
	if broken != nil {
		return fmt.Errorf("nothing was deleted: these files cannot be read, and may name %s:\n%w", script, broken)
	}
	if users != nil {
		return fmt.Errorf("nothing was deleted: %s is named by %s. Set these lists without it first", script, strings.Join(users, ", "))
	}
	if err := c.delete(ctx, key); err != nil {
		return err
	}
	c.say("%s: deleted", script)
	return nil
}
