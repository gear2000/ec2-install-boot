//go:build !stage1

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

func init() {
	exportImage = export
	registryUnreachable = func(err error) (bool, bool) {
		var registry *transport.Error
		if errors.As(err, &registry) {
			return registry.StatusCode >= 500, true
		}
		return false, false
	}
}

// stallTimeout is how long export waits for data from the registry before it gives up.
var stallTimeout = 2 * time.Minute

var errStalled = fmt.Errorf("the registry sent no data for %v: %w", stallTimeout, context.DeadlineExceeded)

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

// ecrHost matches the host of a private ECR registry. The match is its region.
var ecrHost = regexp.MustCompile(`^[0-9]{12}\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com$`)

// registryAuth is no login, except for a private ECR registry: its token comes from the AWS
// credentials, on the instance those of the instance role.
func registryAuth(ctx context.Context, ref name.Reference) (authn.Authenticator, error) {
	host := ref.Context().RegistryStr()
	region := ecrHost.FindStringSubmatch(host)
	if region == nil {
		return authn.Anonymous, nil
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region[1]))
	if err != nil {
		return nil, err
	}
	out, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, fmt.Errorf("get a token for %s: %w", host, err)
	}
	if len(out.AuthorizationData) == 0 || out.AuthorizationData[0].AuthorizationToken == nil {
		return nil, fmt.Errorf("get a token for %s: ECR sent none", host)
	}
	token, err := base64.StdEncoding.DecodeString(*out.AuthorizationData[0].AuthorizationToken)
	if err != nil {
		return nil, fmt.Errorf("get a token for %s: %w", host, err)
	}
	user, password, _ := strings.Cut(string(token), ":")
	return &authn.Basic{Username: user, Password: password}, nil
}
