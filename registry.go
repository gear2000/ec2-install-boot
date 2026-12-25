//go:build !stage1

package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	registryUnreachable = func(err error) (bool, bool) {
		var registry *transport.Error
		if errors.As(err, &registry) {
			// 429: the pull limit of Docker Hub. It ends by itself, so the boot script tries again.
			return registry.StatusCode >= 500 || registry.StatusCode == http.StatusTooManyRequests, true
		}
		return false, false
	}
}

// lookup asks the registry of an image if it has the image. HEAD downloads nothing, and Docker Hub
// does not count it as a pull.
// ponytail: HEAD does not say for which CPU the image is. Reading the manifest would, for one pull more.
func lookup(ctx context.Context, image string) error {
	ref, err := name.ParseReference(image)
	if err != nil {
		return err
	}
	auth, err := registryAuth(ctx, ref)
	if err == nil {
		_, err = remote.Head(ref, remote.WithContext(ctx), remote.WithAuth(auth))
	}
	if err != nil {
		return fmt.Errorf("the registry does not give the image %s: %w", image, err)
	}
	return nil
}

// verdict is what a lookup by the operator says about an image: "" for there, or why an install
// would fail (missing), or why the operator cannot tell (unchecked).
type verdict struct{ missing, unchecked string }

// judge looks an image up for the operator. Outside ECR the instance has no login either, so a
// refusal holds for it too. In ECR it has the rights of its role, so only "not found" is certain.
func judge(ctx context.Context, image string) verdict {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := lookup(ctx, image)
	if err == nil {
		return verdict{}
	}
	var registry *transport.Error
	refused := errors.As(err, &registry)
	ref, badName := name.ParseReference(image)
	switch {
	case badName != nil:
		return verdict{missing: badName.Error()}
	case unreachable(err), !refused, ecrHost.MatchString(ref.Context().RegistryStr()) && registry.StatusCode != http.StatusNotFound:
		return verdict{unchecked: err.Error()}
	}
	return verdict{missing: err.Error()}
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
	err = pull(ctx, ref, out, stalled)
	if err != nil && context.Cause(ctx) == errStalled {
		return fmt.Errorf("%s: %w", image, errStalled)
	}
	return err
}

// pull writes the files of the image to out. The timer stalled runs only while it waits for the registry.
func pull(ctx context.Context, ref name.Reference, out io.Writer, stalled *time.Timer) error {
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
	in := bufio.NewReader(timedReader{files, stalled})
	// Extract writes the end of a tar, 1024 zero bytes, also when it could not read the first layer. They
	// must not go out: stage 0 wipes disk 1 at the first bytes.
	if _, err := in.Peek(1025); err != nil && err != io.EOF {
		return err
	}
	_, err = io.Copy(out, in)
	return err
}

// timedReader gives each read the whole time of the timer. Between two reads the timer stands still: the disk may take
// long, as at the first bytes, when stage 0 formats disk 1. It marks read errors with errBrokeOff.
type timedReader struct {
	io.Reader
	stalled *time.Timer
}

func (r timedReader) Read(p []byte) (int, error) {
	r.stalled.Reset(stallTimeout)
	n, err := r.Reader.Read(p)
	r.stalled.Stop()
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
