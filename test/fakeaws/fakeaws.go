// Package fakeaws is the part of AWS that ec2-install-boot uses, for its tests: the metadata service, S3, EC2
// and SSM on one address. The unit tests and the QEMU test use the same one. It knows two callers and gives
// each only the rights that the README lists: the role of an instance and the operator.
package fakeaws

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bucket is the name of the one bucket. The access keys of the two callers.
const (
	Bucket      = "my-bucket"
	RoleKey     = "AKIDFROMROLE"
	OperatorKey = "AKIDOPERATOR"
)

// Instance is one EC2 instance, as the fake shows it.
type Instance struct {
	State      string // default running
	Tags       map[string]string
	NoMetaTags bool // tags are not allowed in the metadata
	NoProfile  bool
	Volumes    []string
	// Ping is the last ping of its SSM agent. Zero: SSM does not know the instance.
	Ping time.Time
}

// New returns an instance of this bucket with a group, and with its SSM agent online.
func New(group string) *Instance {
	i := &Instance{Tags: map[string]string{"ec2-install-boot-bucket": Bucket}, Volumes: []string{"/dev/xvda", "/dev/sdb"}, Ping: time.Now()}
	if group != "" {
		i.Tags["ec2-install-boot-group-id"] = group
	}
	return i
}

// Server is the fake. Dir holds the objects of the bucket as files.
type Server struct {
	Dir       string
	Instances map[string]*Instance
	PageSize  int // of the lists of S3, EC2 and SSM. Default 1000, and 10 for SSM, as in AWS
	// Fail can make a call fail, with a status and an error code. The call is its IAM action and its object,
	// such as "s3:PutObject instances/i-1/hold". Status 0 lets it go on.
	Fail func(call string) (status int, code string)
	// Rebooted is told of each instance that is rebooted.
	Rebooted func(id string)

	mu    sync.Mutex
	calls []string
}

// Calls returns the calls that changed something or were refused to do so, in order, and forgets them.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

// Edit changes the instances while the server answers nobody else.
func (s *Server) Edit(change func(instances map[string]*Instance)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s.Instances)
}

// refused says if the caller may not do this, or if the test makes it fail. It answers then.
func (s *Server) refused(w http.ResponseWriter, r *http.Request, call string) bool {
	action, object, _ := strings.Cut(call, " ")
	if !slices.Contains([]string{"s3:GetObject", "s3:ListBucket", "ec2:DescribeInstances", "ssm:DescribeInstanceInformation"}, action) {
		s.calls = append(s.calls, call)
	}
	auth := r.Header.Get("Authorization")
	allowed := false
	switch {
	case strings.Contains(auth, "Credential="+RoleKey+"/"):
		allowed = action == "s3:ListBucket" ||
			action == "s3:GetObject" && match(object, "definitions/*/*", "scripts/*", "instances/*/*") ||
			action == "s3:PutObject" && match(object, "instances/*/report") ||
			action == "s3:DeleteObject" && match(object, "instances/*/install")
	case strings.Contains(auth, "Credential="+OperatorKey+"/"):
		allowed = !strings.HasPrefix(action, "s3:") || action == "s3:ListBucket" ||
			match(object, "definitions/*/*", "scripts/*", "instances/*/*")
	}
	status, code := http.StatusForbidden, "AccessDenied"
	if allowed {
		status = 0
		if s.Fail != nil {
			status, code = s.Fail(call)
		}
	}
	if status == 0 {
		return false
	}
	w.WriteHeader(status)
	if strings.HasPrefix(action, "ec2:") {
		fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>%s</Message></Error></Errors></Response>", code, call)
	} else if strings.HasPrefix(action, "ssm:") {
		fmt.Fprintf(w, `{"__type":%q}`, code)
	} else {
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, call)
	}
	return true
}

func match(object string, patterns ...string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { ok, _ := path.Match(p, object); return ok })
}

// ServeHTTP answers for S3, EC2 and SSM.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, ok := strings.CutPrefix(r.URL.Path, "/"+Bucket); ok {
		s.s3(w, r, strings.TrimPrefix(key, "/"))
	} else if r.Header.Get("X-Amz-Target") == "AmazonSSM.DescribeInstanceInformation" {
		s.ssm(w, r)
	} else if r.Method == http.MethodPost && r.URL.Path == "/" {
		s.ec2(w, r)
	} else {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<Error><Code>NoSuchBucket</Code></Error>")
	}
}

func etag(data []byte) string { return fmt.Sprintf("%q", fmt.Sprintf("%x", sha256.Sum256(data))) }

func (s *Server) s3(w http.ResponseWriter, r *http.Request, key string) {
	if key == "" {
		s.listObjects(w, r)
		return
	}
	call := map[string]string{http.MethodGet: "s3:GetObject", http.MethodPut: "s3:PutObject", http.MethodDelete: "s3:DeleteObject"}[r.Method] + " " + key
	if s.refused(w, r, call) {
		return
	}
	name := filepath.Join(s.Dir, filepath.Clean("/"+key))
	old, err := os.ReadFile(name)
	missing := errors.Is(err, fs.ErrNotExist)
	fail := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
	}
	switch r.Method {
	case http.MethodGet:
		if missing {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etag(old))
		w.Write(old)
	case http.MethodPut:
		if want := r.Header.Get("If-Match"); want != "" && missing {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		} else if want != "" && want != etag(old) || r.Header.Get("If-None-Match") == "*" && !missing {
			fail(http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		data, err := io.ReadAll(r.Body)
		if err == nil && strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
			err = errors.New("the fake does not read aws-chunked bodies")
		}
		if err == nil {
			err = os.MkdirAll(filepath.Dir(name), 0o755)
		}
		if err == nil {
			err = os.WriteFile(name, data, 0o644)
		}
		if err != nil {
			fail(http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("ETag", etag(data))
	case http.MethodDelete:
		os.Remove(name)
		os.Remove(filepath.Dir(name)) // S3 has no empty folders
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) pageSize(or int) int {
	if s.PageSize > 0 {
		return s.PageSize
	}
	return or
}

// page returns one page of a list and the token of the next. The token is the index it starts at.
func page[T any](all []T, token string, size int) (part []T, next string) {
	start, _ := strconv.Atoi(token)
	end := min(start+size, len(all))
	if end < len(all) {
		next = strconv.Itoa(end)
	}
	return all[min(start, len(all)):end], next
}

func (s *Server) listObjects(w http.ResponseWriter, r *http.Request) {
	if s.refused(w, r, "s3:ListBucket") {
		return
	}
	type content struct {
		Key          string
		LastModified string
	}
	var all []content
	filepath.WalkDir(s.Dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		key, _ := filepath.Rel(s.Dir, name)
		info, err := d.Info()
		if err == nil && strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
			all = append(all, content{key, info.ModTime().UTC().Format("2006-01-02T15:04:05.000Z")})
		}
		return err
	})
	part, next := page(all, r.URL.Query().Get("continuation-token"), s.pageSize(1000))
	xml.NewEncoder(w).Encode(struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []content
	}{IsTruncated: next != "", NextContinuationToken: next, Contents: part})
}

func (s *Server) ids() []string {
	var ids []string
	for id := range s.Instances {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

type tag struct {
	Key   string `xml:"key"`
	Value string `xml:"value"`
}
type device struct {
	Name string `xml:"deviceName"`
}
type item struct {
	ID       string   `xml:"instanceId"`
	State    string   `xml:"instanceState>name"`
	Tags     []tag    `xml:"tagSet>item"`
	MetaTags string   `xml:"metadataOptions>instanceMetadataTags"`
	Profile  *string  `xml:"iamInstanceProfile>arn"`
	Volumes  []device `xml:"blockDeviceMapping>item"`
}

func (s *Server) ec2(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	values := func(prefix string) []string {
		var all []string
		for n := 1; r.Form.Has(prefix + strconv.Itoa(n)); n++ {
			all = append(all, r.Form.Get(prefix+strconv.Itoa(n)))
		}
		return all
	}
	switch r.Form.Get("Action") {
	case "RebootInstances":
		ids := values("InstanceId.")
		dry := r.Form.Get("DryRun") == "true"
		call := "ec2:RebootInstances " + strings.Join(ids, " ")
		if dry {
			call = "ec2:RebootInstances(dry run) " + strings.Join(ids, " ")
		}
		if s.refused(w, r, call) {
			return
		}
		if dry {
			w.WriteHeader(http.StatusPreconditionFailed)
			fmt.Fprint(w, "<Response><Errors><Error><Code>DryRunOperation</Code><Message>Request would have succeeded</Message></Error></Errors></Response>")
			return
		}
		for _, id := range ids {
			if s.Rebooted != nil {
				s.Rebooted(id)
			}
		}
		fmt.Fprint(w, "<RebootInstancesResponse><return>true</return></RebootInstancesResponse>")
	case "DescribeInstances":
		if s.refused(w, r, "ec2:DescribeInstances") {
			return
		}
		filter, wanted := r.Form.Get("Filter.1.Name"), values("Filter.1.Value.")
		var all []item
		for _, id := range s.ids() {
			i := s.Instances[id]
			hasTag := slices.ContainsFunc(wanted, func(k string) bool { _, ok := i.Tags[k]; return ok })
			if filter == "instance-id" && !slices.Contains(wanted, id) || filter == "tag-key" && !hasTag {
				continue
			}
			n := item{ID: id, State: i.State, MetaTags: "enabled"}
			if n.State == "" {
				n.State = "running"
			}
			if i.NoMetaTags {
				n.MetaTags = "disabled"
			}
			if !i.NoProfile {
				arn := "arn:aws:iam::123456789012:instance-profile/x"
				n.Profile = &arn
			}
			for k, v := range i.Tags {
				n.Tags = append(n.Tags, tag{k, v})
			}
			for _, v := range i.Volumes {
				n.Volumes = append(n.Volumes, device{v})
			}
			all = append(all, n)
		}
		part, next := page(all, r.Form.Get("NextToken"), s.pageSize(1000))
		xml.NewEncoder(w).Encode(struct {
			XMLName xml.Name `xml:"DescribeInstancesResponse"`
			Items   []item   `xml:"reservationSet>item>instancesSet>item"`
			Next    string   `xml:"nextToken,omitempty"`
		}{Items: part, Next: next})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (s *Server) ssm(w http.ResponseWriter, r *http.Request) {
	if s.refused(w, r, "ssm:DescribeInstanceInformation") {
		return
	}
	var in struct {
		Filters    []struct{ Values []string }
		MaxResults int
		NextToken  string
	}
	json.NewDecoder(r.Body).Decode(&in)
	type info struct {
		InstanceId, PingStatus string
		LastPingDateTime       float64
	}
	var all []info
	for _, id := range s.ids() {
		i := s.Instances[id]
		if i.Ping.IsZero() || len(in.Filters) > 0 && !slices.Contains(in.Filters[0].Values, id) {
			continue
		}
		all = append(all, info{id, "Online", float64(i.Ping.Unix())})
	}
	if in.MaxResults == 0 {
		in.MaxResults = 10
	}
	part, next := page(all, in.NextToken, s.pageSize(in.MaxResults))
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	json.NewEncoder(w).Encode(map[string]any{"InstanceInformationList": part, "NextToken": next})
}

// Metadata is the metadata service of one instance. It answers IMDSv2 only: a request without the
// token is refused.
func Metadata(id, group string) http.Handler {
	files := map[string]string{
		"/latest/meta-data/instance-id":                             id,
		"/latest/meta-data/tags/instance/ec2-install-boot-bucket":   Bucket,
		"/latest/meta-data/tags/instance/ec2-install-boot-group-id": group,
		"/latest/meta-data/iam/security-credentials/":               "role",
		"/latest/meta-data/iam/security-credentials/role": `{"Code":"Success","Type":"AWS-HMAC","AccessKeyId":"` + RoleKey +
			`","SecretAccessKey":"s","Token":"t","LastUpdated":"2026-01-01T00:00:00Z","Expiration":"2099-01-01T00:00:00Z"}`,
		"/latest/dynamic/instance-identity/document": `{"region":"eu-west-1"}`,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			fmt.Fprint(w, "the-token")
			return
		}
		if r.Header.Get("X-Aws-Ec2-Metadata-Token") != "the-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := files[r.URL.Path]
		if !ok || body == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	})
}
