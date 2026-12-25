package main

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// store is the part of S3 this program uses, for one bucket.
type store interface {
	get(ctx context.Context, key string) (data []byte, found bool, err error)
	put(ctx context.Context, key string, data []byte) error
	delete(ctx context.Context, key string) error
	list(ctx context.Context, prefix string) ([]string, error)
}

// definition is the content of a definition.env file. An empty field is a key the file does not have.
type definition struct {
	Definition  string // instance files only: a folder under definitions/
	Stage1Image string
	Stage2Image string
	Transition  string // switchroot or kexec
}

// keys are the keys of a definition.env file, in the order they are written.
var keys = []string{"DEFINITION", "STAGE1_IMAGE", "STAGE2_IMAGE", "TRANSITION"}

func (d *definition) field(key string) *string {
	return map[string]*string{"DEFINITION": &d.Definition, "STAGE1_IMAGE": &d.Stage1Image,
		"STAGE2_IMAGE": &d.Stage2Image, "TRANSITION": &d.Transition}[key]
}

func (d definition) String() string {
	s := ""
	for _, key := range keys {
		if v := *d.field(key); v != "" {
			s += key + "=" + v + "\n"
		}
	}
	return s
}

func definitionFolder(name string) string { return "definitions/" + name }
func instanceFolder(id string) string     { return "instances/" + id }

// parseDefinition reads KEY=value lines of the file key as text. Blank lines and # comments are
// skipped. An unknown key is ignored with a warning on stderr.
func parseDefinition(key string, data []byte) (definition, error) {
	var d definition
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return d, fmt.Errorf("%s line %d is not KEY=value: %q", key, i+1, line)
		}
		if f := d.field(name); f != nil {
			*f = value
		} else {
			log.Printf("warning: %s line %d: the unknown key %q is ignored", key, i+1, name)
		}
	}
	if err := checkTransition(d.Transition); err != nil {
		return d, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

func checkTransition(t string) error {
	if t != "" && t != "switchroot" && t != "kexec" {
		return fmt.Errorf("TRANSITION is %q, it must be switchroot or kexec", t)
	}
	return nil
}

// readDefinition reads definitions/<name>/definition.env.
func readDefinition(ctx context.Context, s store, name string) (d definition, key string, found bool, err error) {
	key = definitionFolder(name) + "/definition.env"
	data, found, err := s.get(ctx, key)
	if err != nil || !found {
		return d, key, false, err
	}
	d, err = parseDefinition(key, data)
	if err == nil && d.Definition != "" {
		err = fmt.Errorf("%s: DEFINITION is only for instance files", key)
	}
	return d, key, true, err
}

// resolved is everything S3 says about one instance.
type resolved struct {
	Hold    bool // the hold file exists: nothing else counts
	Local   bool // the local file exists: boot stage 2, install or not
	Install bool // the install file exists
	// Each key and the file it comes from.
	Stage1Image, Stage1From     string
	Stage2Image, Stage2From     string
	Transition, TransitionFrom  string
	RCLocal                     string // the rc.local stage 0 runs, empty for the script baked into the image
	Problem                     string // why stage 0 cannot install: a missing image
}

func (r resolved) String() string {
	yes := map[bool]string{true: "yes", false: "no"}
	return fmt.Sprintf("HOLD=%s\nLOCAL=%s\nINSTALL=%s\n"+
		"STAGE1_IMAGE=%s\nSTAGE1_IMAGE_FROM=%s\nSTAGE2_IMAGE=%s\nSTAGE2_IMAGE_FROM=%s\nTRANSITION=%s\nTRANSITION_FROM=%s\n"+
		"RC_LOCAL=%s\nPROBLEM=%s\nNEXT_BOOT=%s\nNEXT_BOOT_IN_STAGE0=%s\n",
		yes[r.Hold], yes[r.Local], yes[r.Install], r.Stage1Image, r.Stage1From, r.Stage2Image, r.Stage2From,
		r.Transition, r.TransitionFrom, r.RCLocal, r.Problem, r.next(), r.nextInStage0())
}

// next says what the next boot does on a machine that runs stage 2: GRUB boots stage 1.
func (r resolved) next() string {
	switch {
	case r.Hold:
		return "stage 1 hands over to stage 0, which stays in memory and touches no disk (hold)"
	case r.Local && r.Install:
		return "stage 1 boots stage 2 by " + r.Transition + " (local). install is left in S3"
	case r.Local:
		return "stage 1 boots stage 2 by " + r.Transition + " (local)"
	case r.Install:
		return "stage 1 hands over to stage 0, which " + r.stage0Install()
	}
	return "stage 1 boots stage 2 by " + r.Transition
}

// nextInStage0 says what the next boot does on a machine that is in stage 0: GRUB boots stage 0.
func (r resolved) nextInStage0() string {
	switch {
	case r.Hold:
		return "stay in memory and touch no disk (hold)"
	case r.RCLocal != "":
		return "run " + r.RCLocal + " in place of the baked script"
	case r.Install && !r.Local:
		return r.stage0Install()
	}
	return "boot stage 1, which then does what NEXT_BOOT says. Stage 0 stays if disk 0 has no stage 1, " +
		"and once after stage 1 could not boot stage 2"
}

func (r resolved) stage0Install() string {
	switch {
	case r.RCLocal != "":
		return "runs " + r.RCLocal + " in place of the baked script"
	case r.Problem != "":
		return "fails and stays: " + r.Problem
	}
	return "installs " + r.Stage1Image + " as stage 1 and " + r.Stage2Image + " on disk 1, then boots stage 1, " +
		"which boots stage 2 by " + r.Transition
}

// resolve applies the lookup order of the S3 convention to one instance.
func resolve(ctx context.Context, s store, id, group string) (resolved, error) {
	var r resolved
	var err error
	// The three files come first: with hold nothing else is read, so a broken definition.env
	// cannot keep an instance from holding. A failed read is an error, never a missing file.
	for _, f := range []struct {
		name string
		to   *bool
	}{{"hold", &r.Hold}, {"local", &r.Local}, {"install", &r.Install}} {
		if _, *f.to, err = s.get(ctx, instanceFolder(id)+"/"+f.name); err != nil {
			return r, err
		}
	}
	if r.Hold {
		return r, nil
	}

	// The files that can hold the keys, in order: the file of the instance, the definition its
	// DEFINITION names or else that of the group-id tag, and the default. A mistake in any of them
	// is an error, never a reason to go on to the next.
	type file struct {
		key string
		d   definition
	}
	ownKey := instanceFolder(id) + "/definition.env"
	data, _, err := s.get(ctx, ownKey)
	if err != nil {
		return r, err
	}
	own, err := parseDefinition(ownKey, data)
	if err != nil {
		return r, err
	}
	files := []file{{ownKey, own}}
	folders := []string{instanceFolder(id)}
	names := []string{group, "default"}
	if own.Definition != "" {
		names[0] = own.Definition
	}
	for i, name := range names {
		if name == "" {
			continue
		}
		d, key, found, err := readDefinition(ctx, s, name)
		if err != nil {
			return r, err
		}
		if !found && i == 0 && own.Definition != "" {
			return r, fmt.Errorf("%s names DEFINITION=%s, but %s does not exist", ownKey, own.Definition, key)
		}
		folders = append(folders, definitionFolder(name))
		if found {
			files = append(files, file{key, d})
		}
	}

	for _, k := range []struct {
		key         string
		value, from *string
	}{{"STAGE1_IMAGE", &r.Stage1Image, &r.Stage1From}, {"STAGE2_IMAGE", &r.Stage2Image, &r.Stage2From},
		{"TRANSITION", &r.Transition, &r.TransitionFrom}} {
		for _, f := range files {
			if v := *f.d.field(k.key); v != "" {
				*k.value, *k.from = v, f.key
				break
			}
		}
	}
	if r.Transition == "" {
		r.Transition, r.TransitionFrom = "switchroot", "(the default)"
	}
	var missing []string
	for _, k := range []struct{ key, value string }{{"STAGE1_IMAGE", r.Stage1Image}, {"STAGE2_IMAGE", r.Stage2Image}} {
		if k.value == "" {
			missing = append(missing, k.key)
		}
	}
	if missing != nil {
		var searched []string
		for _, f := range files {
			searched = append(searched, f.key)
		}
		r.Problem = fmt.Sprintf("no %s in %s", strings.Join(missing, " and no "), strings.Join(searched, ", "))
	}

	for _, folder := range folders {
		_, found, err := s.get(ctx, folder+"/rc.local")
		if err != nil {
			return r, err
		}
		if found {
			r.RCLocal = folder + "/rc.local"
			break
		}
	}
	return r, nil
}
