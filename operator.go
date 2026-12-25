//go:build !stage1

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/google/go-containerregistry/pkg/name"
)

func init() {
	operateCommand = func(ctx context.Context, args []string, out io.Writer) error {
		return operate(ctx, openAccount, args, out)
	}
}

// account is what the operator commands use: one bucket, and the EC2 call that reboots an instance.
type account struct {
	store
	reboot func(ctx context.Context, id string) error
}

// openAccount uses the operator's normal AWS credentials and region.
func openAccount(ctx context.Context, bucketName string) (account, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return account{}, err
	}
	client := ec2.NewFromConfig(cfg)
	return account{newBucket(cfg, bucketName), func(ctx context.Context, id string) error {
		if _, err := client.RebootInstances(ctx, &ec2.RebootInstancesInput{InstanceIds: []string{id}}); err != nil {
			return fmt.Errorf("reboot %s: %w", id, err)
		}
		return nil
	}}, nil
}

var (
	validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validID   = regexp.MustCompile(`^i-[0-9a-f]+$`)
	// flagKeys are the flags of "set" and the keys they set.
	flagKeys = map[string]string{"definition": "DEFINITION", "stage1-image": "STAGE1_IMAGE",
		"stage2-image": "STAGE2_IMAGE", "transition": "TRANSITION"}
)

// operate runs the definition and instance commands.
func operate(ctx context.Context, open func(context.Context, string) (account, error), args []string, out io.Writer) error {
	command := args[0] + " " + args[1]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	bucketName := flags.String("bucket", os.Getenv("EC2_INSTALL_BOOT_BUCKET"), "")
	values := map[string]*string{}
	var group string
	var reboot bool
	wantArgs := 1
	switch command {
	case "definition list":
		wantArgs = 0
	case "definition set-rc-local", "instance set-rc-local":
		wantArgs = 2
	case "definition set", "instance set":
		for f := range flagKeys {
			if f != "definition" || args[0] == "instance" {
				values[f] = flags.String(f, "", "")
			}
		}
	case "instance show":
		flags.StringVar(&group, "group-id", "", "")
	case "instance hold", "instance clear-hold", "instance local", "instance clear-local",
		"instance install", "instance clear-install":
		flags.BoolVar(&reboot, "reboot", false, "")
	case "definition show", "definition delete", "definition delete-rc-local",
		"instance delete", "instance delete-rc-local":
	default:
		return fmt.Errorf("unknown command %q\n%s", command, usage)
	}

	// The flag package stops at the first argument that is not a flag. Go on after it.
	var words []string
	for rest := args[2:]; ; {
		if err := flags.Parse(rest); err != nil {
			return fmt.Errorf("%w\n%s", err, usage)
		}
		if flags.NArg() == 0 {
			break
		}
		words = append(words, flags.Arg(0))
		rest = flags.Args()[1:]
	}
	if len(words) != wantArgs {
		return fmt.Errorf("%s takes %d arguments, not %d\n%s", command, wantArgs, len(words), usage)
	}
	if *bucketName == "" {
		return errors.New("no bucket: use --bucket or EC2_INSTALL_BOOT_BUCKET")
	}
	var folder string
	if wantArgs > 0 {
		valid := validName
		folder = definitionFolder(words[0])
		if args[0] == "instance" {
			valid = validID
			folder = instanceFolder(words[0])
		}
		if !valid.MatchString(words[0]) {
			return fmt.Errorf("%q is not a valid %s name", words[0], args[0])
		}
	}
	given := map[string]string{}
	flags.Visit(func(f *flag.Flag) {
		if key, ok := flagKeys[f.Name]; ok {
			given[key] = f.Value.String()
		}
	})
	if len(values) > 0 && len(given) == 0 {
		return fmt.Errorf("%s needs a key to set\n%s", command, usage)
	}
	a, err := open(ctx, *bucketName)
	if err != nil {
		return err
	}

	switch command {
	case "definition list":
		keys, err := a.list(ctx, "definitions/")
		if err != nil {
			return err
		}
		for _, key := range keys {
			if parts := strings.Split(key, "/"); len(parts) == 3 && parts[2] == "definition.env" {
				fmt.Fprintln(out, parts[1])
			}
		}
		return nil
	case "definition set", "instance set":
		return setKeys(ctx, a, folder+"/definition.env", given)
	case "definition show":
		d, key, found, err := readDefinition(ctx, a, words[0])
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", key)
		}
		if err != nil {
			return err
		}
		_, found, err = a.get(ctx, folder+"/rc.local")
		if err != nil {
			return err
		}
		fmt.Fprint(out, d)
		if found {
			fmt.Fprintf(out, "RC_LOCAL=%s/rc.local\n", folder)
		}
		return nil
	case "instance show":
		r, err := resolve(ctx, a, words[0], group)
		if err != nil {
			return err
		}
		if group == "" {
			fmt.Fprintln(out, "GROUP_ID=(not given: definitions/<group-id tag>/ was not read)")
		}
		fmt.Fprint(out, r)
		return nil
	case "definition delete", "instance delete":
		keys, err := a.list(ctx, folder+"/")
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := a.delete(ctx, key); err != nil {
				return err
			}
		}
		return nil
	case "definition set-rc-local", "instance set-rc-local":
		data, err := os.ReadFile(words[1])
		if err != nil {
			return err
		}
		return a.put(ctx, folder+"/rc.local", data)
	case "definition delete-rc-local", "instance delete-rc-local":
		return a.delete(ctx, folder+"/rc.local")
	}
	// hold, local and install, and their clear- commands.
	if file, clear := strings.CutPrefix(args[1], "clear-"); clear {
		err = a.delete(ctx, folder+"/"+file)
	} else {
		err = a.put(ctx, folder+"/"+file, nil)
	}
	if err != nil || !reboot {
		return err
	}
	return a.reboot(ctx, words[0])
}

// setKeys sets the given keys in the definition.env file key, and keeps the others. An empty value
// removes the key. The result is checked before it is written: images must be valid names,
// TRANSITION switchroot or kexec, and DEFINITION must name a definition that exists.
func setKeys(ctx context.Context, s store, key string, given map[string]string) error {
	data, _, err := s.get(ctx, key)
	if err != nil {
		return err
	}
	d, err := parseDefinition(key, data)
	if err != nil {
		return fmt.Errorf("%w. Fix it or delete it first", err)
	}
	for k, v := range given {
		*d.field(k) = v
	}
	for _, image := range []string{d.Stage1Image, d.Stage2Image} {
		if image == "" {
			continue
		}
		if _, err := name.ParseReference(image); err != nil {
			return err
		}
	}
	if err := checkTransition(d.Transition); err != nil {
		return err
	}
	if d.Definition != "" {
		if !validName.MatchString(d.Definition) {
			return fmt.Errorf("%q is not a valid definition name", d.Definition)
		}
		_, other, found, err := readDefinition(ctx, s, d.Definition)
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", other)
		}
		if err != nil {
			return err
		}
	}
	return s.put(ctx, key, []byte(d.String()))
}
