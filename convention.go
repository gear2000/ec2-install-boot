package main

import (
	"context"
	"errors"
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

// definition is the content of a definition.env file.
type definition struct {
	Image      string
	Transition string // kexec or reboot, empty when the file does not say
	Definition string // instance files only: a folder under definitions/
}

func (d definition) String() string {
	s := ""
	for _, kv := range [][2]string{{"DEFINITION", d.Definition}, {"IMAGE", d.Image}, {"TRANSITION", d.Transition}} {
		if kv[1] != "" {
			s += kv[0] + "=" + kv[1] + "\n"
		}
	}
	return s
}

func definitionFolder(name string) string { return "definitions/" + name }
func instanceFolder(id string) string     { return "instances/" + id }

// errDefinition marks a definition that is missing or wrong, as opposed to S3 not answering.
var errDefinition = errors.New("no usable definition")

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
			return d, fmt.Errorf("line %d is not KEY=value: %q", i+1, line)
		}
		switch name {
		case "IMAGE":
			d.Image = value
		case "TRANSITION":
			d.Transition = value
		case "DEFINITION":
			d.Definition = value
		default:
			log.Printf("warning: %s line %d: the unknown key %q is ignored", key, i+1, name)
		}
	}
	return d, checkTransition(d.Transition)
}

func checkTransition(t string) error {
	if t != "" && t != "kexec" && t != "reboot" {
		return fmt.Errorf("TRANSITION is %q, it must be kexec or reboot", t)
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
		err = errors.New("DEFINITION is only for instance files")
	}
	if err == nil && d.Image == "" {
		err = errors.New("IMAGE is missing")
	}
	if err != nil {
		return d, key, true, fmt.Errorf("%w: %s: %w", errDefinition, key, err)
	}
	return d, key, true, nil
}

// resolved is everything S3 says about one instance.
type resolved struct {
	Image      string
	Transition string
	Source     string // the file IMAGE and TRANSITION come from
	RCLocal    string // the rc.local to run, empty for the script baked into the image
	Install    bool   // the install file exists
	Problem    string // why there is no Image
}

func (r resolved) String() string {
	install := "none"
	if r.Install {
		install = "pending"
	}
	return fmt.Sprintf("IMAGE=%s\nTRANSITION=%s\nSOURCE=%s\nRC_LOCAL=%s\nINSTALL=%s\nPROBLEM=%s\n",
		r.Image, r.Transition, r.Source, r.RCLocal, install, r.Problem)
}

// resolve applies the lookup order of the S3 convention to one instance.
func resolve(ctx context.Context, s store, id, group string) (resolved, error) {
	var r resolved
	key := instanceFolder(id) + "/definition.env"
	data, _, err := s.get(ctx, key)
	if err != nil {
		return r, err
	}
	own, err := parseDefinition(key, data)
	if err != nil {
		return r, fmt.Errorf("%s: %w", key, err)
	}

	d, source, err := resolveImage(ctx, s, own, key, group)
	switch {
	case errors.Is(err, errDefinition):
		// Not fatal here: an instance with nothing to install does not need an image.
		r.Problem = err.Error()
	case err != nil:
		return r, err
	default:
		r.Image, r.Transition, r.Source = d.Image, d.Transition, source
		if r.Transition == "" {
			r.Transition = "kexec"
		}
	}

	folders := []string{instanceFolder(id)}
	if own.Definition != "" {
		folders = append(folders, definitionFolder(own.Definition))
	} else if group != "" {
		folders = append(folders, definitionFolder(group))
	}
	for _, folder := range append(folders, definitionFolder("default")) {
		_, found, err := s.get(ctx, folder+"/rc.local")
		if err != nil {
			return r, err
		}
		if found {
			r.RCLocal = folder + "/rc.local"
			break
		}
	}

	_, r.Install, err = s.get(ctx, instanceFolder(id)+"/install")
	return r, err
}

// resolveImage returns the first definition that applies, and the file its IMAGE comes from.
// A TRANSITION in the file of the instance wins over the TRANSITION of that definition.
func resolveImage(ctx context.Context, s store, own definition, ownKey, group string) (definition, string, error) {
	if own.Image != "" {
		return own, ownKey, nil
	}
	d, key, err := findDefinition(ctx, s, own, ownKey, group)
	if own.Transition != "" {
		d.Transition = own.Transition
	}
	return d, key, err
}

// findDefinition returns the definition that DEFINITION names, or else that of the group, or else the default.
func findDefinition(ctx context.Context, s store, own definition, ownKey, group string) (definition, string, error) {
	if own.Definition != "" {
		d, key, found, err := readDefinition(ctx, s, own.Definition)
		if err == nil && !found {
			err = fmt.Errorf("%w: %s names DEFINITION=%s, but %s does not exist", errDefinition, ownKey, own.Definition, key)
		}
		return d, key, err
	}
	for _, name := range []string{group, "default"} {
		if name == "" {
			continue
		}
		if d, key, found, err := readDefinition(ctx, s, name); found || err != nil {
			return d, key, err
		}
	}
	return definition{}, "", fmt.Errorf("%w: no %s, no definition for the group-id %q, and no definitions/default/definition.env", errDefinition, ownKey, group)
}
