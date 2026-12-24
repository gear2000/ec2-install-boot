// ec2-install-boot manages the S3 bucket that says what each EC2 instance installs and boots.
// The same binary runs on the instance, where the boot script uses "self" and "export".
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

const usage = `usage: ec2-install-boot COMMAND [--bucket BUCKET]

The bucket can also come from EC2_INSTALL_BOOT_BUCKET.

  definition list
  definition set NAME --image IMAGE [--transition kexec|reboot]
  definition show NAME
  definition delete NAME                  delete the whole folder
  definition set-rc-local NAME FILE
  definition delete-rc-local NAME

  instance set ID --definition NAME
  instance set ID --image IMAGE [--transition kexec|reboot]
  instance show ID [--group-id GROUP]     what the instance gets, and if an install is pending
  instance delete ID                      delete the whole folder
  instance set-rc-local ID FILE
  instance delete-rc-local ID
  instance install ID                     install at the next boot of the memory OS
  instance cancel ID                      take the install back

On the instance, with the bucket from its tags:

  self show                               "instance show" for this instance
  self get KEY                            write an S3 object to stdout
  self delete KEY                         delete an S3 object
  export IMAGE                            write the filesystem of an OCI image to stdout, as tar`

func main() {
	log.SetFlags(0)
	log.SetPrefix("ec2-install-boot: ")
	ctx, args := context.Background(), os.Args[1:]
	var err error
	switch {
	case len(args) == 2 && args[0] == "export":
		err = export(ctx, args[1], os.Stdout)
	case len(args) >= 2 && args[0] == "self":
		err = self(ctx, args[1:], os.Stdout)
	case len(args) >= 2:
		err = operate(ctx, openBucket, args, os.Stdout)
	default:
		err = errors.New(usage)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// export streams, so the image never has to fit in RAM.
// ponytail: public images only. A private registry needs credentials on the instance.
// ponytail: the library writes the newest layer first. A hard link whose target a later layer
// changed or deleted comes out wrong or makes tar fail, and a relative link that points outside the
// image is left out. Unpacking layer by layer from the oldest would fix the first.
func export(ctx context.Context, image string, out io.Writer) error {
	ref, err := name.ParseReference(image)
	if err != nil {
		return err
	}
	img, err := remote.Image(ref, remote.WithContext(ctx))
	if err != nil {
		return err
	}
	files := mutate.Extract(img)
	defer files.Close()
	_, err = io.Copy(out, files)
	return err
}

func self(ctx context.Context, args []string, out io.Writer) error {
	command := strings.Join(args[:1], "")
	if want := map[string]int{"show": 1, "get": 2, "delete": 2}[command]; want != len(args) {
		return errors.New(usage)
	}
	t, err := openThisInstance(ctx)
	if err != nil {
		return err
	}
	switch command {
	case "show":
		r, err := resolve(ctx, t.store, t.id, t.group)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "INSTANCE_ID=%s\n%s", t.id, r)
		return err
	case "get":
		data, found, err := t.store.get(ctx, args[1])
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", args[1])
		}
		if err != nil {
			return err
		}
		_, err = out.Write(data)
		return err
	default:
		return t.store.delete(ctx, args[1])
	}
}

var (
	validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validID   = regexp.MustCompile(`^i-[0-9a-f]+$`)
)

// operate runs the definition and instance commands.
func operate(ctx context.Context, open func(context.Context, string) (store, error), args []string, out io.Writer) error {
	command := args[0] + " " + args[1]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() {}
	bucketName := flags.String("bucket", os.Getenv("EC2_INSTALL_BOOT_BUCKET"), "")
	var d definition
	var group string
	wantArgs := 1
	switch command {
	case "definition list":
		wantArgs = 0
	case "definition set-rc-local", "instance set-rc-local":
		wantArgs = 2
	case "instance set":
		flags.StringVar(&d.Definition, "definition", "", "")
		fallthrough
	case "definition set":
		flags.StringVar(&d.Image, "image", "", "")
		flags.StringVar(&d.Transition, "transition", "", "")
	case "instance show":
		flags.StringVar(&group, "group-id", "", "")
	case "definition show", "definition delete", "definition delete-rc-local",
		"instance delete", "instance delete-rc-local", "instance install", "instance cancel":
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
	s, err := open(ctx, *bucketName)
	if err != nil {
		return err
	}

	switch command {
	case "definition list":
		keys, err := s.list(ctx, "definitions/")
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
		if err := checkDefinition(ctx, s, d); err != nil {
			return err
		}
		return s.put(ctx, folder+"/definition.env", []byte(d.String()))
	case "definition show":
		d, key, found, err := readDefinition(ctx, s, words[0])
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", key)
		}
		if err != nil {
			return err
		}
		_, found, err = s.get(ctx, folder+"/rc.local")
		if err != nil {
			return err
		}
		fmt.Fprint(out, d)
		if found {
			fmt.Fprintf(out, "RC_LOCAL=%s/rc.local\n", folder)
		}
		return nil
	case "instance show":
		r, err := resolve(ctx, s, words[0], group)
		if err != nil {
			return err
		}
		fmt.Fprint(out, r)
		return nil
	case "definition delete", "instance delete":
		keys, err := s.list(ctx, folder+"/")
		if err == nil && len(keys) == 0 {
			err = fmt.Errorf("%s/ does not exist", folder)
		}
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := s.delete(ctx, key); err != nil {
				return err
			}
		}
		return nil
	case "definition set-rc-local", "instance set-rc-local":
		data, err := os.ReadFile(words[1])
		if err != nil {
			return err
		}
		return s.put(ctx, folder+"/rc.local", data)
	case "definition delete-rc-local", "instance delete-rc-local":
		return deleteExisting(ctx, s, folder+"/rc.local")
	case "instance install":
		return s.put(ctx, folder+"/install", nil)
	case "instance cancel":
		return deleteExisting(ctx, s, folder+"/install")
	}
	panic("no code for " + command)
}

// checkDefinition is the check on write: an existing DEFINITION, or an IMAGE with a valid TRANSITION.
func checkDefinition(ctx context.Context, s store, d definition) error {
	if d.Definition != "" {
		if d.Image != "" || d.Transition != "" {
			return errors.New("use --definition or --image and --transition, not both")
		}
		_, key, found, err := readDefinition(ctx, s, d.Definition)
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", key)
		}
		return err
	}
	if d.Image == "" {
		return errors.New("--image is empty")
	}
	if _, err := name.ParseReference(d.Image); err != nil {
		return err
	}
	return checkTransition(d.Transition)
}

// deleteExisting fails on a missing object, because S3 itself does not.
func deleteExisting(ctx context.Context, s store, key string) error {
	_, found, err := s.get(ctx, key)
	if err == nil && !found {
		err = fmt.Errorf("%s does not exist", key)
	}
	if err != nil {
		return err
	}
	return s.delete(ctx, key)
}
