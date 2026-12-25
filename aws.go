package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

type bucket struct {
	name   string
	client *s3.Client
}

func newBucket(cfg aws.Config, name string) bucket {
	return bucket{name, s3.NewFromConfig(cfg, func(o *s3.Options) {
		// Objects written by other tools often have no checksum. That is not worth a warning on every read.
		o.DisableLogOutputChecksumValidationSkipped = true
	})}
}

// openBucket uses the operator's normal AWS credentials and region.
func openBucket(ctx context.Context, name string) (store, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return newBucket(cfg, name), nil
}

func (b bucket) get(ctx context.Context, key string) ([]byte, bool, error) {
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &b.name, Key: &key})
	var missing *types.NoSuchKey
	if errors.As(err, &missing) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read s3://%s/%s: %w", b.name, key, err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, false, fmt.Errorf("read s3://%s/%s: %w", b.name, key, err)
	}
	return data, true, nil
}

func (b bucket) put(ctx context.Context, key string, data []byte) error {
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &b.name, Key: &key, Body: bytes.NewReader(data)})
	if err != nil {
		return fmt.Errorf("write s3://%s/%s: %w", b.name, key, err)
	}
	return nil
}

func (b bucket) delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.name, Key: &key})
	if err != nil {
		return fmt.Errorf("delete s3://%s/%s: %w", b.name, key, err)
	}
	return nil
}

func (b bucket) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: &b.name, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", b.name, prefix, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, *o.Key)
		}
	}
	return keys, nil
}

// thisInstance is what the metadata service says about the instance this program runs on.
type thisInstance struct {
	id, group string
	store     store
}

// openThisInstance takes the credentials from the instance role, and the bucket from the tags.
// ponytail: the bucket must be in the region of the instance. S3 answers with a redirect error if not.
func openThisInstance(ctx context.Context) (thisInstance, error) {
	var t thisInstance
	cfg, err := config.LoadDefaultConfig(ctx, config.WithEC2IMDSRegion())
	if err != nil {
		return t, err
	}
	metadata := imds.NewFromConfig(cfg)
	if t.id, _, err = readMetadata(ctx, metadata, "instance-id"); err != nil {
		return t, err
	}
	if t.group, _, err = readMetadata(ctx, metadata, "tags/instance/ec2-install-boot-group-id"); err != nil {
		return t, err
	}
	name, found, err := readMetadata(ctx, metadata, "tags/instance/ec2-install-boot-bucket")
	if err != nil {
		return t, err
	}
	if !found || name == "" {
		return t, errors.New("the instance metadata has no tag ec2-install-boot-bucket: set the tag, and allow tags in instance metadata")
	}
	t.store = newBucket(cfg, name)
	return t, nil
}

func readMetadata(ctx context.Context, c *imds.Client, path string) (value string, found bool, err error) {
	out, err := c.GetMetadata(ctx, &imds.GetMetadataInput{Path: path})
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read instance metadata %s: %w", path, err)
	}
	defer out.Content.Close()
	data, err := io.ReadAll(out.Content)
	if err != nil {
		return "", false, fmt.Errorf("read instance metadata %s: %w", path, err)
	}
	return string(data), true, nil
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
