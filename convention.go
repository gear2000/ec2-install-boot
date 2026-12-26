package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
)

// reader is the part of S3 that the lookup uses.
type reader interface {
	get(ctx context.Context, key string) (data []byte, found bool, err error)
}

// keys are the keys of a definition.env file, in the order they are written. DEFINITION is only for
// the file of an instance. The others are looked up, each on its own and as a whole: lists are not merged.
var keys = []string{"DEFINITION", "STAGE0_SCRIPTS", "STAGE2_SCRIPTS", "STAGE1_IMAGE", "STAGE2_IMAGE", "TRANSITION"}

// definition is the content of a definition.env file: the keys that have a value.
type definition map[string]string

func (d definition) String() string {
	s := ""
	for _, key := range keys {
		if d[key] != "" {
			s += key + "=" + d[key] + "\n"
		}
	}
	return s
}

func definitionFile(name string) string   { return "definitions/" + name + "/definition.env" }
func instanceFile(id, name string) string { return "instances/" + id + "/" + name }
func scriptFile(name string) string       { return "scripts/" + name }

// mistake is an error in the files of the bucket, which the operator fixes, as opposed to a failed read.
type mistake string

func (m mistake) Error() string { return string(m) }

func mistakef(format string, args ...any) error { return mistake(fmt.Sprintf(format, args...)) }

// parseDefinition reads KEY=value lines of the file key as text. Blank lines and # comments are
// skipped. An unknown key is ignored, and warn is told.
func parseDefinition(key string, data []byte, warn func(string)) (definition, error) {
	d := definition{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		switch {
		case !ok:
			return d, mistakef("%s line %d is not KEY=value: %q", key, i+1, line)
		case !slices.Contains(keys, name):
			warn(fmt.Sprintf("%s line %d: the unknown key %q is ignored", key, i+1, name))
		case value == "":
			delete(d, name)
		default:
			d[name] = value
		}
	}
	if t := d["TRANSITION"]; t != "" && t != "switchroot" && t != "kexec" {
		return d, mistakef("%s: TRANSITION is %q, it must be switchroot or kexec", key, t)
	}
	if d["DEFINITION"] != "" && strings.HasPrefix(key, "definitions/") {
		return d, mistakef("%s: DEFINITION is only for instance files", key)
	}
	return d, nil
}

// file is one definition.env that the keys can come from.
type file struct {
	key string
	d   definition
}

func readFile(ctx context.Context, s reader, key string) (f file, found bool, err error) {
	data, found, err := s.get(ctx, key)
	if err != nil {
		return f, false, err
	}
	d, err := parseDefinition(key, data, warnOnce)
	return file{key, d}, found, err
}

// warned is the set of warnings printed. The UI runs commands at the same time, so the mutex guards it.
var (
	warned   = map[string]bool{}
	warnedMu sync.Mutex
)

// warnOnce prints a warning once, also when a command reads the same file for many instances.
func warnOnce(warning string) {
	warnedMu.Lock()
	defer warnedMu.Unlock()
	if !warned[warning] {
		warned[warning] = true
		log.Print("warning: ", warning)
	}
}

// filesOf returns the files that can hold the keys of an instance, in the order of the lookup: its
// own, the definition its DEFINITION names or else that of its group-id tag, and the default. A
// mistake in any of them is an error, never a reason to go on to the next.
func filesOf(ctx context.Context, s reader, ownKey, group string) ([]file, error) {
	own, _, err := readFile(ctx, s, ownKey)
	if err != nil {
		return nil, err
	}
	files := []file{own}
	named := own.d["DEFINITION"]
	for _, name := range slices.Compact([]string{cmp.Or(named, group), "default"}) {
		if name == "" || definitionFile(name) == ownKey {
			continue
		}
		f, found, err := readFile(ctx, s, definitionFile(name))
		if err != nil {
			return nil, err
		}
		if !found && name == named {
			return nil, mistakef("%s names DEFINITION=%s, but %s does not exist", ownKey, named, f.key)
		}
		if found {
			files = append(files, f)
		}
	}
	return files, nil
}

// setting is the value of a key, and the file it comes from.
type setting struct{ value, from string }

// settings looks up each key on its own: the first file that has it gives it.
func settings(files []file) map[string]setting {
	found := map[string]setting{"TRANSITION": {"switchroot", "(the default)"}}
	for _, key := range keys[1:] {
		for _, f := range files {
			if v := f.d[key]; v != "" {
				found[key] = setting{v, f.key}
				break
			}
		}
	}
	return found
}

// noImage says which image is missing, in the words of the error of an install. Empty: none.
func noImage(found map[string]setting, files []file) string {
	var missing, searched []string
	for _, key := range []string{"STAGE1_IMAGE", "STAGE2_IMAGE"} {
		if found[key].value == "" {
			missing = append(missing, key)
		}
	}
	if missing == nil {
		return ""
	}
	for _, f := range files {
		searched = append(searched, f.key)
	}
	return fmt.Sprintf("no %s in %s", strings.Join(missing, " and no "), strings.Join(searched, ", "))
}

// resolved is everything that the boot scripts read from S3.
type resolved struct {
	hold    bool // the hold file exists: nothing else counts
	local   bool // the local file exists: boot stage 2, install or not
	install bool // the install file exists
	found   map[string]setting
	problem string // why stage 0 cannot install: a missing image
}

func (r resolved) String() string {
	yes := map[bool]string{true: "yes", false: "no"}
	s := fmt.Sprintf("HOLD=%s\nLOCAL=%s\nINSTALL=%s\n", yes[r.hold], yes[r.local], yes[r.install])
	for _, key := range keys[1:] {
		s += key + "=" + r.found[key].value + "\n"
	}
	return s + "PROBLEM=" + r.problem + "\n"
}

// resolve applies the lookup order of the S3 convention to one instance.
func resolve(ctx context.Context, s reader, id, group string) (resolved, error) {
	var r resolved
	// The three files come first: with hold nothing else is read, so a broken definition.env
	// cannot keep an instance from holding. A failed read is an error, never a missing file.
	for _, f := range []struct {
		name string
		to   *bool
	}{{"hold", &r.hold}, {"local", &r.local}, {"install", &r.install}} {
		var err error
		if _, *f.to, err = s.get(ctx, instanceFile(id, f.name)); err != nil {
			return r, err
		}
	}
	if r.hold {
		return r, nil
	}
	files, err := filesOf(ctx, s, instanceFile(id, "definition.env"), group)
	if err != nil {
		return r, err
	}
	r.found = settings(files)
	r.problem = noImage(r.found, files)
	return r, nil
}
