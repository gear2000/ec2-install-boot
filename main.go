// ec2-install-boot manages the S3 bucket that says what each EC2 instance installs and boots.
// The same binary runs on the instance, where the boot script uses "self" and "export".
// The stage 1 build (-tags stage1) has only "self": no install code and no operator commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const usage = `usage: ec2-install-boot COMMAND [--bucket BUCKET]

The bucket can also come from EC2_INSTALL_BOOT_BUCKET.

  definition list
  definition set NAME [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
                                          set the keys given, keep the others. An empty value removes the key
  definition show NAME
  definition delete NAME                  delete the whole folder
  definition set-rc-local NAME FILE
  definition delete-rc-local NAME

  instance set ID [--definition NAME] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
  instance show ID [--group-id GROUP]     the files of the instance, each key and where it comes from,
                                          and what the next boot does
  instance delete ID                      delete the whole folder
  instance set-rc-local ID FILE
  instance delete-rc-local ID
  instance hold ID [--reboot]             create hold: stay in stage 0 and touch no disk
  instance clear-hold ID [--reboot]
  instance local ID [--reboot]            create local: boot stage 2, even with install there
  instance clear-local ID [--reboot]
  instance install ID [--reboot]          create install: stage 0 installs both stages
  instance clear-install ID [--reboot]
                                          --reboot: then reboot the instance (EC2 RebootInstances)

On the instance, with the bucket from its tags:

  self show                               "instance show" for this instance
  self get KEY                            write an S3 object to stdout
  self delete KEY                         delete an S3 object
  export IMAGE                            write the filesystem of an OCI image to stdout, as tar`

// exitUnreachable is the exit status when the metadata service, S3 or a registry cannot be
// reached. The boot script then tries again.
const exitUnreachable = 75

// The commands that the stage 1 build leaves out. export.go and operator.go set them.
var (
	exportImage    func(ctx context.Context, image string, out io.Writer) error
	operateCommand func(ctx context.Context, args []string, out io.Writer) error
	// registryUnreachable is the part of unreachable that knows the errors of the registry client.
	registryUnreachable = func(error) (unreachable, known bool) { return false, false }
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("ec2-install-boot: ")
	args := os.Args[1:]
	// export has its own limit, on the time without data.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var err error
	switch {
	case len(args) == 2 && args[0] == "export" && exportImage != nil:
		err = exportImage(context.Background(), args[1], os.Stdout)
	case len(args) >= 2 && args[0] == "self":
		err = self(ctx, args[1:], os.Stdout)
	case len(args) >= 2 && operateCommand != nil:
		err = operateCommand(ctx, args, os.Stdout)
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
	var dns *net.DNSError
	var op *net.OpError
	var timeout interface{ Timeout() bool }
	if u, known := registryUnreachable(err); known {
		return u
	}
	switch {
	case errors.As(err, &response) && response.HTTPStatusCode() != 0: // 0: the SDK got no answer
		return response.HTTPStatusCode() >= 500
	case errors.As(err, &dns) && dns.IsNotFound:
		return false // a registry name that does not exist is a mistake in the image name
	case errors.As(err, &op), errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, io.EOF), errors.Is(err, errBrokeOff): // io.EOF: the server hung up without an answer
		return true
	}
	return errors.As(err, &timeout) && timeout.Timeout()
}

// errBrokeOff marks a read error while the layers come in, such as a connection reset by HTTP/2,
// whose error types cannot be matched.
var errBrokeOff = errors.New("the download of the image broke off")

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
