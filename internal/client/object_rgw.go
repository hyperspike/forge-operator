package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// RGWOpts reach one bucket on a Ceph RADOS Gateway as the gateway user that
// owns it: what an ObjectBucketClaim's ConfigMap and Secret hold.
type RGWOpts struct {
	// Endpoint is the gateway's host and port.
	Endpoint string
	TLS      bool
	Region   string
	// AccessKey and SecretKey are the bucket owner's.
	AccessKey string
	SecretKey string
}

// URL is the gateway's base URL.
func (o RGWOpts) URL() string {
	if o.TLS {
		return "https://" + o.Endpoint
	}
	return "http://" + o.Endpoint
}

// RGW manages a bucket that Rook created for an ObjectBucketClaim. Rook makes
// the bucket and its owner, and deletes them with the claim; RGW keeps the
// configuration that S3 holds and that the owner may set: versioning,
// lifecycle rules and the bucket policy that grants the bucket to another
// gateway user.
type RGW interface {
	// Owner is the ID of the gateway user the client acts as.
	Owner() (string, error)
	// Secure turns on versioning and sets the lifecycle rules S3 and GCS
	// buckets get.
	Secure(bucket string) error
	// Grant sets in bucket's policy what user, another gateway user, may
	// do: write and read backups, read a backup to restore it, or nothing,
	// replacing what an earlier Grant gave the same user and leaving other
	// users' grants alone.
	Grant(bucket, user string, access RGWAccess) error
	// DeletePrefix deletes the objects under prefix in bucket. Their
	// versions are kept for the noncurrent expiry.
	DeletePrefix(bucket, prefix string) error
}

// RGWAccess is what a bucket policy grants another gateway user.
type RGWAccess int

const (
	// RGWNone removes the user's grants.
	RGWNone RGWAccess = iota
	// RGWBackup lets the user list, read and write, but not delete.
	RGWBackup
	// RGWRestore lets the user list and read.
	RGWRestore
)

type rgwClient struct {
	ctx context.Context
	svc *s3.Client
}

// NewRGW returns a client for the gateway at opts' endpoint, as the user whose
// keys opts holds.
func NewRGW(ctx context.Context, opts RGWOpts) RGW {
	region := opts.Region
	if region == "" {
		// RGW signs with whatever region the request names, and Rook's
		// default is us-east-1.
		region = "us-east-1"
	}
	svc := s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(opts.URL()),
		Credentials:  credentials.NewStaticCredentialsProvider(opts.AccessKey, opts.SecretKey, ""),
		// Rook's bucket names may hold dots, and the gateway's Service has
		// no wildcard DNS for virtual-hosted buckets.
		UsePathStyle: true,
		// Gateways before Ceph Squid don't know S3's flexible checksums.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &rgwClient{ctx: ctx, svc: svc}
}

func (c *rgwClient) Owner() (string, error) {
	out, err := c.svc.ListBuckets(c.ctx, &s3.ListBucketsInput{})
	if err != nil {
		return "", err
	}
	if out.Owner == nil || aws.ToString(out.Owner.ID) == "" {
		return "", errors.New("the gateway didn't say which user owns the bucket")
	}
	return aws.ToString(out.Owner.ID), nil
}

func (c *rgwClient) Secure(bucket string) error {
	if _, err := c.svc.PutBucketVersioning(c.ctx, &s3.PutBucketVersioningInput{
		Bucket:                  &bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		return fmt.Errorf("versioning: %w", err)
	}
	if _, err := c.svc.PutBucketLifecycleConfiguration(c.ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                 &bucket,
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: lifecycleRules()},
	}); err != nil {
		return fmt.Errorf("lifecycle: %w", err)
	}
	return nil
}

// rgwPrincipal is the bucket policy principal of a gateway user. A user of a
// tenant has the ID tenant$user, and the tenant goes in the ARN's account.
func rgwPrincipal(user string) map[string][]string {
	tenant, name, ok := strings.Cut(user, "$")
	if !ok {
		tenant, name = "", user
	}
	return map[string][]string{"AWS": {"arn:aws:iam::" + tenant + ":user/" + name}}
}

// rgwSid is the prefix of the Sids of user's statements. Sids are
// alphanumeric, and gateway user IDs needn't be.
func rgwSid(user string) string {
	sum := sha256.Sum256([]byte(user))
	return "ForgeOperator" + hex.EncodeToString(sum[:])[:16]
}

// rgwStatements are the statements granting user access to bucket.
func rgwStatements(bucket, user string, access RGWAccess) []policyStatement {
	sid := rgwSid(user)
	arn := "arn:aws:s3:::" + bucket
	switch access {
	case RGWBackup:
		return []policyStatement{
			{
				Sid: sid + "List", Effect: allow, Principal: rgwPrincipal(user),
				Action:   []string{s3ListBucket, "s3:ListBucketMultipartUploads", "s3:GetBucketLocation"},
				Resource: []string{arn},
			},
			{
				Sid: sid + "Write", Effect: allow, Principal: rgwPrincipal(user),
				Action: []string{
					"s3:GetObject", "s3:PutObject",
					"s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
				},
				Resource: []string{arn + "/*"},
			},
		}
	case RGWRestore:
		return []policyStatement{
			{
				Sid: sid + "List", Effect: allow, Principal: rgwPrincipal(user),
				Action:   []string{s3ListBucket, "s3:GetBucketLocation"},
				Resource: []string{arn},
			},
			{
				Sid: sid + "Read", Effect: allow, Principal: rgwPrincipal(user),
				Action:   []string{"s3:GetObject"},
				Resource: []string{arn + "/*"},
			},
		}
	}
	return nil
}

func isAPIError(err error, codes ...string) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, c := range codes {
		if apiErr.ErrorCode() == c {
			return true
		}
	}
	return false
}

// rgwPolicy is a bucket policy, keeping the statements of others as they
// are. Policies written by hand may give a statement's Action, Resource or
// Principal as a string rather than a list, so they aren't decoded.
type rgwPolicy struct {
	Version   string            `json:"Version"`
	Statement []json.RawMessage `json:"Statement"`
}

func (c *rgwClient) Grant(bucket, user string, access RGWAccess) error {
	policy := rgwPolicy{Version: policyVersion}
	out, err := c.svc.GetBucketPolicy(c.ctx, &s3.GetBucketPolicyInput{Bucket: &bucket})
	switch {
	case isAPIError(err, "NoSuchBucketPolicy"):
	case isNoSuchBucket(err):
		if access == RGWNone {
			return nil
		}
		return err
	case err != nil:
		return err
	default:
		if err := json.Unmarshal([]byte(aws.ToString(out.Policy)), &policy); err != nil {
			return fmt.Errorf("bucket %s's policy: %w", bucket, err)
		}
	}
	sid := rgwSid(user)
	kept := policy.Statement[:0]
	for _, raw := range policy.Statement {
		var st struct{ Sid string }
		if err := json.Unmarshal(raw, &st); err == nil && strings.HasPrefix(st.Sid, sid) {
			continue
		}
		kept = append(kept, raw)
	}
	policy.Statement = kept
	for _, st := range rgwStatements(bucket, user, access) {
		raw, err := json.Marshal(st)
		if err != nil {
			return err
		}
		policy.Statement = append(policy.Statement, raw)
	}
	if len(policy.Statement) == 0 {
		if _, err := c.svc.DeleteBucketPolicy(c.ctx, &s3.DeleteBucketPolicyInput{Bucket: &bucket}); err != nil &&
			!isAPIError(err, "NoSuchBucketPolicy", "NoSuchBucket") {
			return err
		}
		return nil
	}
	doc, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	_, err = c.svc.PutBucketPolicy(c.ctx, &s3.PutBucketPolicyInput{Bucket: &bucket, Policy: aws.String(string(doc))})
	return err
}

func (c *rgwClient) DeletePrefix(bucket, prefix string) error {
	return deletePrefix(c.ctx, c.svc, bucket, prefix)
}
