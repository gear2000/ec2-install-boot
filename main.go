// ec2-install-boot manages the S3 bucket that says what each EC2 instance installs and boots.
// The same binary runs on the instance, where the boot script uses "self", "lookup" and "export".
// The stage 1 build (-tags stage1) has only "self show": no install code and no operator commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"slices"
	"time"

	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// version is the commit this binary was built from. The Dockerfile sets it.
var version = "unknown"

// exitUnreachable is the exit status of the commands on the instance when the metadata service, S3
// or a registry cannot be reached. The boot script then tries again.
const exitUnreachable = 75

// unreachableError marks an error that ends the program with exitUnreachable.
type unreachableError struct{ error }

func (u unreachableError) Unwrap() error { return u.error }

// run executes the command line. commands.go replaces it with the full set of commands.
var run = func(args []string, out io.Writer) error {
	if !slices.Equal(args, []string{"self", "show"}) {
		return errors.New("usage: ec2-install-boot self show")
	}
	return onInstance(func(ctx context.Context) error { return selfShow(ctx, out) })
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("ec2-install-boot: ")
	if err := run(os.Args[1:], os.Stdout); err != nil {
		log.Print(err)
		if errors.As(err, new(unreachableError)) {
			os.Exit(exitUnreachable)
		}
		os.Exit(1)
	}
}

// onInstance runs a command of the boot script, for at most a minute.
func onInstance(command func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return retryable(command(ctx))
}

func retryable(err error) error {
	if err != nil && unreachable(err) {
		return unreachableError{err}
	}
	return err
}

// registryUnreachable is the part of unreachable that knows the errors of the registry client.
var registryUnreachable = func(error) (unreachable, known bool) { return false, false }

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

// selfShow prints what S3 says about this instance, as the KEY=value lines that stage0.sh and
// stage1.sh compare. They match whole values, so operators get their own output from "instance show".
func selfShow(ctx context.Context, out io.Writer) error {
	t, err := openThisInstance(ctx)
	if err != nil {
		return err
	}
	r, err := resolve(ctx, t.bucket, t.id, t.group)
	if err == nil {
		err = sortScripts(r.found)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "INSTANCE_ID=%s\n%s", t.id, r)
	return err
}

// sortScripts gives stage 0 the lists of scripts in the order in which the scripts run. A list that is not valid is
// a mistake. Stage 1 ignores both lists, so its build does nothing here.
var sortScripts = func(map[string]setting) error { return nil }
