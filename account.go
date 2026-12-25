//go:build !stage1

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// put writes an object. With over it writes only over that version, or only if there is still no
// object, so that two operators cannot undo each other.
func (b bucket) put(ctx context.Context, key string, data []byte, over *object) error {
	in := &s3.PutObjectInput{Bucket: &b.name, Key: &key, Body: bytes.NewReader(data)}
	switch {
	case over != nil && over.found:
		in.IfMatch = &over.etag
	case over != nil:
		in.IfNoneMatch = aws.String("*")
	}
	_, err := b.client.PutObject(ctx, in)
	var response *smithyhttp.ResponseError
	if over != nil && errors.As(err, &response) {
		status := response.HTTPStatusCode()
		// 404: the object that was read is gone. If there was none, it is the bucket that does not exist.
		if status == http.StatusPreconditionFailed || status == http.StatusConflict || status == http.StatusNotFound && over.found {
			return changedError(key)
		}
	}
	if err != nil {
		return fmt.Errorf("write s3://%s/%s: %w", b.name, key, err)
	}
	return nil
}

// changedError is the key of an object that is not what it was when it was read.
type changedError string

func (key changedError) Error() string {
	return "somebody else changed " + string(key) + " at the same time. Nothing was written: run the command again"
}

func (b bucket) delete(ctx context.Context, key string) error {
	if _, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.name, Key: &key}); err != nil {
		return fmt.Errorf("delete s3://%s/%s: %w", b.name, key, err)
	}
	return nil
}

// entry is one object in a listing.
type entry struct {
	key      string
	modified time.Time
}

func (b bucket) list(ctx context.Context, prefix string) ([]entry, error) {
	var entries []entry
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: &b.name, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", b.name, prefix, err)
		}
		for _, o := range page.Contents {
			// The S3 console makes an object with this name for each folder.
			if !strings.HasSuffix(*o.Key, "/") {
				entries = append(entries, entry{*o.Key, aws.ToTime(o.LastModified)})
			}
		}
	}
	return entries, nil
}

// account is what the commands of the operator use: one bucket, EC2 and SSM. It reads each object and
// asks for each image once, so that a command works on one picture and reads little for a fleet.
type account struct {
	bucket
	ec2      *ec2.Client
	ssm      *ssm.Client
	objects  map[string]object
	verdicts map[string]verdict
}

// openAccount uses the operator's normal AWS credentials and region. The time limit is one for each
// call, so a command for many instances does not stop in the middle.
func openAccount(ctx context.Context, bucketName string) (*account, error) {
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithHTTPClient(awshttp.NewBuildableClient().WithTimeout(time.Minute)))
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, errors.New("no AWS region: set AWS_REGION, or AWS_PROFILE to a profile with a region")
	}
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return nil, fmt.Errorf("no AWS credentials: set AWS_PROFILE, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY: %w", err)
	}
	return &account{newBucket(cfg, bucketName), ec2.NewFromConfig(cfg), ssm.NewFromConfig(cfg),
		map[string]object{}, map[string]verdict{}}, nil
}

func (a *account) read(ctx context.Context, key string) (object, error) {
	if o, ok := a.objects[key]; ok {
		return o, nil
	}
	o, err := a.bucket.read(ctx, key)
	if err == nil {
		a.objects[key] = o
	}
	return o, err
}

func (a *account) get(ctx context.Context, key string) (data []byte, found bool, err error) {
	o, err := a.read(ctx, key)
	return o.data, o.found, err
}

// put and delete keep the picture of the bucket right for what the command reads later.
func (a *account) put(ctx context.Context, key string, data []byte, over *object) error {
	delete(a.objects, key)
	return a.bucket.put(ctx, key, data, over)
}

func (a *account) delete(ctx context.Context, key string) error {
	delete(a.objects, key)
	return a.bucket.delete(ctx, key)
}

func (a *account) judge(ctx context.Context, image string) verdict {
	v, ok := a.verdicts[image]
	if !ok {
		v = judge(ctx, image)
		a.verdicts[image] = v
	}
	return v
}

// names returns the names of the definitions, or of the scripts, in the bucket.
func (a *account) names(ctx context.Context, folder string) ([]string, error) {
	entries, err := a.list(ctx, folder+"/")
	var names []string
	for _, e := range entries {
		name := strings.TrimPrefix(e.key, folder+"/")
		if folder == "definitions" {
			var isFile bool
			if name, isFile = strings.CutSuffix(name, "/definition.env"); !isFile {
				continue
			}
		}
		if !strings.Contains(name, "/") {
			names = append(names, name)
		}
	}
	return names, err
}

// instance is what EC2 says about an instance.
type instance struct {
	name, state   string
	bucket, group string // its tags
	tags          bool   // the instance can read its tags: they are allowed in the metadata
	profile       bool   // it has an instance profile, and so credentials
	volumes       []string
}

// live says if the instance can boot again: a stopped one reads its definition when it starts.
func (i instance) live() bool { return i.state != "terminated" && i.state != "shutting-down" }

// The tags that tell an instance where to look.
const bucketTag, groupTag = "ec2-install-boot-bucket", "ec2-install-boot-group-id"

// instances asks EC2 with a filter. Unlike a list of IDs, a filter leaves out IDs that do not exist.
func (a *account) instances(ctx context.Context, filter string, values ...string) (map[string]instance, error) {
	found := map[string]instance{}
	for start := 0; start < len(values); start += 200 { // EC2 takes at most 200 values
		pages := ec2.NewDescribeInstancesPaginator(a.ec2, &ec2.DescribeInstancesInput{MaxResults: aws.Int32(1000),
			Filters: []ec2types.Filter{{Name: &filter, Values: values[start:min(start+200, len(values))]}}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("cannot read the instances from EC2, which needs the right ec2:DescribeInstances: %w", err)
			}
			for _, r := range page.Reservations {
				for _, i := range r.Instances {
					n := instance{profile: i.IamInstanceProfile != nil}
					if i.State != nil {
						n.state = string(i.State.Name)
					}
					if i.MetadataOptions != nil {
						n.tags = i.MetadataOptions.InstanceMetadataTags == ec2types.InstanceMetadataTagsStateEnabled
					}
					for _, t := range i.Tags {
						switch aws.ToString(t.Key) {
						case "Name":
							n.name = aws.ToString(t.Value)
						case bucketTag:
							n.bucket = aws.ToString(t.Value)
						case groupTag:
							n.group = aws.ToString(t.Value)
						}
					}
					for _, v := range i.BlockDeviceMappings {
						n.volumes = append(n.volumes, aws.ToString(v.DeviceName))
					}
					found[aws.ToString(i.InstanceId)] = n
				}
			}
		}
	}
	return found, nil
}

// reboot reboots an instance. With check it only asks EC2 if the operator may.
func (a *account) reboot(ctx context.Context, check bool, ids ...string) error {
	_, err := a.ec2.RebootInstances(ctx, &ec2.RebootInstancesInput{InstanceIds: ids, DryRun: &check})
	var api smithy.APIError
	if check && errors.As(err, &api) && api.ErrorCode() == "DryRunOperation" {
		return nil // the answer of EC2 to a check that passes
	}
	if err != nil {
		return fmt.Errorf("EC2 does not reboot %s, which needs the right ec2:RebootInstances: %w", strings.Join(ids, " "), err)
	}
	return nil
}

// ping is the last sign of life of the SSM agent, which runs in stage 0 and in stage 2.
type ping struct {
	status string
	last   time.Time
}

// pings asks SSM about all instances, or about one.
func (a *account) pings(ctx context.Context, id string) (map[string]ping, error) {
	in := &ssm.DescribeInstanceInformationInput{MaxResults: aws.Int32(50)}
	if id != "" {
		in = &ssm.DescribeInstanceInformationInput{Filters: []ssmtypes.InstanceInformationStringFilter{
			{Key: aws.String("InstanceIds"), Values: []string{id}}}}
	}
	found := map[string]ping{}
	pages := ssm.NewDescribeInstanceInformationPaginator(a.ssm, in)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, i := range page.InstanceInformationList {
			found[aws.ToString(i.InstanceId)] = ping{string(i.PingStatus), aws.ToTime(i.LastPingDateTime)}
		}
	}
	return found, nil
}

// advice is a line on what to do, for the errors of AWS that do not say it.
func advice(err error) string {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return ""
	}
	switch api.ErrorCode() {
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "IllegalLocationConstraintException":
		return "The bucket is in another region: set AWS_REGION to the region of the bucket and its instances."
	case "NoSuchBucket":
		return "Check --bucket and EC2_INSTALL_BOOT_BUCKET."
	case "AccessDenied":
		return "S3 also says this for a file that does not exist, when s3:ListBucket is not allowed on the bucket."
	case "ExpiredToken", "ExpiredTokenException", "RequestExpired":
		return "Your AWS login has ended: log in again."
	}
	return ""
}
