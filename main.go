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
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

const usage = `usage: ec2-install-boot COMMAND [--bucket BUCKET]

The bucket can also come from EC2_INSTALL_BOOT_BUCKET.

  definition list
  definition set NAME --image IMAGE [--transition kexec|reboot|switchroot]
  definition show NAME
  definition delete NAME                  delete the whole folder
  definition set-rc-local NAME FILE
  definition delete-rc-local NAME

  instance set ID --definition NAME [--transition kexec|reboot|switchroot]
  instance set ID --image IMAGE [--transition kexec|reboot|switchroot]
  instance set ID --transition kexec|reboot|switchroot
  instance show ID [--group-id GROUP]     what the instance gets, which of install, hold and
                                          local are there, and what its next boot does
  instance delete ID                      delete the whole folder
  instance set-rc-local ID FILE
  instance delete-rc-local ID
  instance install ID                     install at the next boot of the memory OS
  instance cancel ID                      take the install back
  instance hold ID                        stay in the memory OS and touch no disk
  instance clear-hold ID
  instance local ID                       boot the OS on disk 1, even with install there
  instance clear-local ID

On the instance, with the bucket from its tags:

  self show                               "instance show" for this instance
  self get KEY                            write an S3 object to stdout
  self delete KEY                         delete an S3 object
  export IMAGE                            write the filesystem of an OCI image to stdout, as tar`

// exitUnreachable is the exit status when the metadata service, S3 or a registry cannot be
// reached. The boot script then tries again.
const exitUnreachable = 75

func main() {
	log.SetFlags(0)
	log.SetPrefix("ec2-install-boot: ")
	args := os.Args[1:]
	// export has its own limit, on the time without data.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var err error
	switch {
	case len(args) == 2 && args[0] == "export":
		err = export(context.Background(), args[1], os.Stdout)
	case len(args) >= 2 && args[0] == "self":
		err = self(ctx, args[1:], os.Stdout)
	case len(args) >= 2:
		err = operate(ctx, openBucket, args, os.Stdout)
	default:
		err = errors.New(usage)
	}
	if err != nil {
		log.Print(err)
		if unreachable(err) {
			os.Exit(exitUnreachable)
		}
		os.Exit(1)
	}
}

// unreachable says if err means that a service could not be reached, timed out or answered with
// a server error, as opposed to a mistake in the configuration. A failed write to stdout is not
// a network error: it means that the reader, tar, failed.
func unreachable(err error) bool {
	var response *smithyhttp.ResponseError
	var registry *transport.Error
	var dns *net.DNSError
	var op *net.OpError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.As(err, &response) && response.HTTPStatusCode() != 0: // 0: the SDK got no answer
		return response.HTTPStatusCode() >= 500
	case errors.As(err, &registry):
		return registry.StatusCode >= 500
	case errors.As(err, &dns) && dns.IsNotFound:
		return false // a registry name that does not exist is a mistake in IMAGE
	case errors.As(err, &op), errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, io.EOF), errors.Is(err, errBrokeOff): // io.EOF: the server hung up without an answer
		return true
	}
	return errors.As(err, &timeout) && timeout.Timeout()
}

// stallTimeout is how long export waits for data from the registry before it gives up.
var stallTimeout = 2 * time.Minute

var errStalled = fmt.Errorf("the registry sent no data for %v: %w", stallTimeout, context.DeadlineExceeded)

// errBrokeOff marks a read error while the layers come in, such as a connection reset by HTTP/2,
// whose error types cannot be matched.
var errBrokeOff = errors.New("the download of the image broke off")

// export streams, so the image never has to fit in RAM. A private ECR registry gets a token
// from the instance role. Every other registry is used without a login.
// ponytail: the library writes the newest layer first. A hard link whose target a later layer
// changed or deleted comes out wrong or makes tar fail, and a relative link that points outside the
// image is left out. Unpacking layer by layer from the oldest would fix the first.
func export(ctx context.Context, image string, out io.Writer) error {
	ref, err := name.ParseReference(image)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := time.AfterFunc(stallTimeout, func() { cancel(errStalled) })
	defer stalled.Stop()
	err = pull(ctx, ref, out, func() { stalled.Reset(stallTimeout) })
	if err != nil && context.Cause(ctx) == errStalled {
		return fmt.Errorf("%s: %w", image, errStalled)
	}
	return err
}

// pull writes the files of the image to out, and calls alive each time data arrives.
func pull(ctx context.Context, ref name.Reference, out io.Writer, alive func()) error {
	auth, err := registryAuth(ctx, ref)
	if err != nil {
		return err
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(auth))
	if err != nil {
		return err
	}
	files := mutate.Extract(img)
	defer files.Close()
	_, err = io.Copy(out, onRead{files, alive})
	return err
}

// onRead calls alive after each read that returned data, and marks read errors with errBrokeOff.
type onRead struct {
	io.Reader
	alive func()
}

func (r onRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.alive()
	}
	if err != nil && err != io.EOF {
		err = fmt.Errorf("%w: %w", errBrokeOff, err)
	}
	return n, err
}

func self(ctx context.Context, args []string, out io.Writer) error {
	command := args[0]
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
		"instance delete", "instance delete-rc-local", "instance install", "instance cancel",
		"instance hold", "instance clear-hold", "instance local", "instance clear-local":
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
		if err := checkDefinition(ctx, s, d, args[0] == "instance"); err != nil {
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
		return s.delete(ctx, folder+"/rc.local")
	case "instance install":
		return s.put(ctx, folder+"/install", nil)
	case "instance cancel":
		return s.delete(ctx, folder+"/install")
	case "instance hold", "instance local":
		return s.put(ctx, folder+"/"+args[1], nil)
	case "instance clear-hold", "instance clear-local":
		return s.delete(ctx, folder+"/"+strings.TrimPrefix(args[1], "clear-"))
	}
	panic("no code for " + command)
}

// checkDefinition is the check on write. A definition needs an IMAGE. The file of an instance needs
// an IMAGE, a DEFINITION that exists, or a TRANSITION alone, and not both IMAGE and DEFINITION.
func checkDefinition(ctx context.Context, s store, d definition, instance bool) error {
	switch {
	case d.Definition != "" && d.Image != "":
		return errors.New("use --definition or --image, not both")
	case d.Definition != "":
		_, key, found, err := readDefinition(ctx, s, d.Definition)
		if err == nil && !found {
			err = fmt.Errorf("%s does not exist", key)
		}
		if err != nil {
			return err
		}
	case d.Image != "":
		if _, err := name.ParseReference(d.Image); err != nil {
			return err
		}
	case !instance:
		return errors.New("--image is empty")
	case d.Transition == "":
		return errors.New("use --definition, --image or --transition")
	}
	return checkTransition(d.Transition)
}
