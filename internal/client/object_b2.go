package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// B2Settings are the operator's Backblaze B2 configuration that isn't per
// Gitea. The endpoints are Backblaze's unless set; tests point them at an
// emulator.
type B2Settings struct {
	IAMEndpoint string
	STSEndpoint string
	// S3Endpoint replaces https://s3.<region>.backblazeb2.com.
	S3Endpoint string
}

// B2 is the operator's B2 configuration.
var B2 B2Settings

const (
	b2IAMEndpoint = "https://iam.backblazeb2.com"
	b2STSEndpoint = "https://sts.backblazeb2.com"
	// B2Audience is the audience of the ServiceAccount token Gitea trades at
	// B2's STS, and the client ID of the cluster's OIDC provider in B2 IAM.
	B2Audience = "sts.backblazeb2.com"

	// The environment variables holding the operator's own B2 IAM access
	// key.
	b2AccessKeyEnv = "B2_ACCESS_KEY_ID"
	b2SecretKeyEnv = "B2_SECRET_ACCESS_KEY"

	// b2BucketPolicyName is the inline policy granting a Gitea's user or
	// role its own bucket. B2 IAM has no managed policies.
	b2BucketPolicyName = "bucket-access"
)

// B2S3Host is the host of B2's S3-compatible API in region.
func B2S3Host(region string) string {
	return "s3." + region + ".backblazeb2.com"
}

// B2STSEndpoint is where Gitea trades its ServiceAccount token for B2
// credentials.
func B2STSEndpoint() string {
	if B2.STSEndpoint != "" {
		return B2.STSEndpoint
	}
	return b2STSEndpoint
}

// B2ObjectClient manages buckets and IAM identities on Backblaze B2 through
// its S3-compatible and AWS-shaped IAM APIs. B2 IAM differs from AWS's: it
// has inline policies only, no permissions boundaries or tags, and no KMS,
// so buckets use B2's own encryption (SSE-B2).
type B2ObjectClient struct {
	ObjectClient
	ctx    context.Context
	svc    *s3.Client
	iam    *iam.Client
	region string
}

var (
	_ WorkloadIdentity = (*B2ObjectClient)(nil)
	_ BackupAccess     = (*B2ObjectClient)(nil)
	_ Users            = (*B2ObjectClient)(nil)
)

// Users is a client that makes bare IAM users, which BackupAccess then
// grants buckets: the identity a forge writes offsite backups as, in a
// provider other than its own storage's.
type Users interface {
	EnsureUser(userName string) error
}

// B2Clients are the clients a B2ObjectClient uses.
type B2Clients struct {
	S3  *s3.Client
	IAM *iam.Client
}

// NewB2ObjectClient wraps already-configured clients, for tests.
func NewB2ObjectClient(ctx context.Context, c B2Clients, opts *ObjectOpts) ObjectClient {
	return &B2ObjectClient{ctx: ctx, svc: c.S3, iam: c.IAM, region: opts.Region}
}

// Auth uses the operator's IAM access key from B2_ACCESS_KEY_ID and
// B2_SECRET_ACCESS_KEY.
func (b *B2ObjectClient) Auth(opts *ObjectOpts) error {
	access, secret := os.Getenv(b2AccessKeyEnv), os.Getenv(b2SecretKeyEnv)
	if access == "" || secret == "" {
		return fmt.Errorf("type b2 needs the operator's B2 IAM access key in %s and %s", b2AccessKeyEnv, b2SecretKeyEnv)
	}
	if opts.Region == "" {
		return errors.New("type b2 needs a region")
	}
	creds := credentials.NewStaticCredentialsProvider(access, secret, "")
	endpoint := opts.Endpoint
	if B2.S3Endpoint != "" {
		endpoint = B2.S3Endpoint
	}
	if endpoint == "" {
		endpoint = B2S3Host(opts.Region)
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	iamEndpoint := B2.IAMEndpoint
	if iamEndpoint == "" {
		iamEndpoint = b2IAMEndpoint
	}
	b.region = opts.Region
	b.svc = s3.New(s3.Options{
		Region: opts.Region, BaseEndpoint: aws.String(endpoint), Credentials: creds,
		// Bucket names may hold dots, which break virtual-hosted TLS.
		UsePathStyle:               true,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	// B2 IAM accepts any SigV4 region, used consistently.
	b.iam = iam.New(iam.Options{Region: "us-east-1", BaseEndpoint: aws.String(iamEndpoint), Credentials: creds})
	return nil
}

func (b *B2ObjectClient) Provider() string { return "b2" }

func (b *B2ObjectClient) ListBuckets() ([]string, error) {
	out, err := b.svc.ListBuckets(b.ctx, &s3.ListBucketsInput{})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Buckets))
	for _, bucket := range out.Buckets {
		names = append(names, aws.ToString(bucket.Name))
	}
	return names, nil
}

// b2LifecycleRules expire noncurrent versions and abandoned uploads. B2
// keeps every version of an object, and allows no rules whose prefixes
// overlap, so repository archives can't expire sooner as they do on S3.
func b2LifecycleRules() []types.LifecycleRule {
	return []types.LifecycleRule{{
		ID:     aws.String("expire-noncurrent"),
		Status: types.ExpirationStatusEnabled,
		Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
		NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{
			NoncurrentDays: aws.Int32(noncurrentDays),
		},
		AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{
			DaysAfterInitiation: aws.Int32(multipartDays),
		},
	}}
}

// CreateBucket creates a private bucket, which B2 always versions, encrypts
// it with SSE-B2 and sets its lifecycle rules. A B2 account makes buckets
// only in its own region.
func (b *B2ObjectClient) CreateBucket(bucket string) error {
	if _, err := b.svc.CreateBucket(b.ctx, &s3.CreateBucketInput{
		Bucket: &bucket,
		ACL:    types.BucketCannedACLPrivate,
		CreateBucketConfiguration: &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(b.region),
		},
	}); err != nil {
		return err
	}
	if err := b.secureBucket(bucket); err != nil {
		return errors.Join(err, emptyAndDeleteBucket(b.ctx, b.svc, bucket))
	}
	return nil
}

func (b *B2ObjectClient) secureBucket(bucket string) error {
	if _, err := b.svc.PutBucketEncryption(b.ctx, &s3.PutBucketEncryptionInput{
		Bucket: &bucket,
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
			Rules: []types.ServerSideEncryptionRule{{
				ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256},
			}},
		},
	}); err != nil {
		return fmt.Errorf("encryption: %w", err)
	}
	if _, err := b.svc.PutBucketLifecycleConfiguration(b.ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                 &bucket,
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: b2LifecycleRules()},
	}); err != nil {
		return fmt.Errorf("lifecycle: %w", err)
	}
	return nil
}

func (b *B2ObjectClient) DeleteBucket(bucket string) error {
	return emptyAndDeleteBucket(b.ctx, b.svc, bucket)
}

func isIAMMissing(err error) bool {
	_, ok := errors.AsType[*iamtypes.NoSuchEntityException](err)
	return ok || isAPIError(err, "NoSuchEntity")
}

// b2UserExists reports whether the IAM user exists, reading every page of
// ListUsers.
func (b *B2ObjectClient) userExists(user string) (bool, error) {
	pages := iam.NewListUsersPaginator(b.iam, &iam.ListUsersInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(b.ctx)
		if err != nil {
			return false, err
		}
		for _, u := range page.Users {
			if aws.ToString(u.UserName) == user {
				return true, nil
			}
		}
	}
	return false, nil
}

// putPolicy sets an inline policy on who. B2 limits a user's inline
// policies to 2,048 characters in all, which a bucket, a backup and a
// restore grant fit in.
func (b *B2ObjectClient) putPolicy(who Principal, name, doc string) error {
	if who.Role != "" {
		_, err := b.iam.PutRolePolicy(b.ctx, &iam.PutRolePolicyInput{
			RoleName: &who.Role, PolicyName: &name, PolicyDocument: &doc,
		})
		return err
	}
	_, err := b.iam.PutUserPolicy(b.ctx, &iam.PutUserPolicyInput{
		UserName: &who.User, PolicyName: &name, PolicyDocument: &doc,
	})
	return err
}

func (b *B2ObjectClient) deletePolicy(who Principal, name string) error {
	var err error
	if who.Role != "" {
		_, err = b.iam.DeleteRolePolicy(b.ctx, &iam.DeleteRolePolicyInput{RoleName: &who.Role, PolicyName: &name})
	} else {
		_, err = b.iam.DeleteUserPolicy(b.ctx, &iam.DeleteUserPolicyInput{UserName: &who.User, PolicyName: &name})
	}
	if isIAMMissing(err) {
		return nil
	}
	return err
}

// Credentials makes sure userName exists with an inline policy granting it
// the bucket, and returns a new access key for it, after deleting the keys
// it had (NewKey): the operator has none of them stored.
func (b *B2ObjectClient) Credentials(userName, bucketName string) (string, string, error) {
	if err := b.EnsureUser(userName); err != nil {
		return "", "", err
	}
	doc, err := bucketAccess(bucketName, "")
	if err != nil {
		return "", "", err
	}
	if err := b.putPolicy(Principal{User: userName}, b2BucketPolicyName, doc); err != nil {
		return "", "", err
	}
	return b.NewKey(userName, "")
}

// deleteAccessKeys deletes userName's keys but keep.
// EnsureUser creates the IAM user userName, with no policies, unless it
// exists.
func (b *B2ObjectClient) EnsureUser(userName string) error {
	found, err := b.userExists(userName)
	if err != nil || found {
		return err
	}
	_, err = b.iam.CreateUser(b.ctx, &iam.CreateUserInput{UserName: &userName})
	return err
}

func (b *B2ObjectClient) deleteAccessKeys(userName, keep string) error {
	out, err := b.iam.ListAccessKeys(b.ctx, &iam.ListAccessKeysInput{UserName: &userName})
	if err != nil {
		return err
	}
	for _, k := range out.AccessKeyMetadata {
		if id := aws.ToString(k.AccessKeyId); id != keep {
			if err := b.DeleteKey(userName, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// NewKey deletes userName's keys other than current, which may be one an
// earlier NewKey made and lost, since B2 allows a user two, then makes
// another.
func (b *B2ObjectClient) NewKey(userName, current string) (string, string, error) {
	if err := b.deleteAccessKeys(userName, current); err != nil {
		return "", "", err
	}
	out, err := b.iam.CreateAccessKey(b.ctx, &iam.CreateAccessKeyInput{UserName: &userName})
	if err != nil {
		return "", "", err
	}
	return aws.ToString(out.AccessKey.AccessKeyId), aws.ToString(out.AccessKey.SecretAccessKey), nil
}

func (b *B2ObjectClient) DeleteKey(userName, accessID string) error {
	_, err := b.iam.DeleteAccessKey(b.ctx, &iam.DeleteAccessKeyInput{UserName: &userName, AccessKeyId: &accessID})
	if isIAMMissing(err) {
		return nil
	}
	return err
}

// DeleteUser deletes the user with its inline policies and keys. A user
// that doesn't exist is already deleted.
func (b *B2ObjectClient) DeleteUser(userName string) error {
	found, err := b.userExists(userName)
	if err != nil || !found {
		return err
	}
	policies, err := b.iam.ListUserPolicies(b.ctx, &iam.ListUserPoliciesInput{UserName: &userName})
	if err != nil && !isIAMMissing(err) {
		return err
	}
	if policies != nil {
		for _, name := range policies.PolicyNames {
			if err := b.deletePolicy(Principal{User: userName}, name); err != nil {
				return err
			}
		}
	}
	if err := b.deleteAccessKeys(userName, ""); err != nil && !isIAMMissing(err) {
		return err
	}
	_, err = b.iam.DeleteUser(b.ctx, &iam.DeleteUserInput{UserName: &userName})
	if isIAMMissing(err) {
		return nil
	}
	return err
}

// oidcProvider returns the ARN of the cluster's OIDC provider in B2 IAM,
// registering it the first time. One provider serves every Gitea of the
// cluster, so it isn't deleted with them.
func (b *B2ObjectClient) oidcProvider(issuer string) (string, error) {
	host := strings.TrimSuffix(strings.TrimPrefix(issuer, "https://"), "/")
	out, err := b.iam.ListOpenIDConnectProviders(b.ctx, &iam.ListOpenIDConnectProvidersInput{})
	if err != nil {
		return "", err
	}
	for _, p := range out.OpenIDConnectProviderList {
		if arn := aws.ToString(p.Arn); strings.HasSuffix(arn, ":oidc-provider/"+host) {
			return arn, nil
		}
	}
	created, err := b.iam.CreateOpenIDConnectProvider(b.ctx, &iam.CreateOpenIDConnectProviderInput{
		Url:          aws.String("https://" + host),
		ClientIDList: []string{B2Audience},
	})
	if err != nil {
		return "", fmt.Errorf("register the cluster's OIDC issuer %s in B2 IAM: %w", host, err)
	}
	return aws.ToString(created.OpenIDConnectProviderArn), nil
}

// b2TrustPolicy lets only Gitea's ServiceAccount assume the role, with a
// token for B2's audience.
func b2TrustPolicy(providerARN, issuer string, opts *RoleOpts) (string, error) {
	host := strings.TrimSuffix(strings.TrimPrefix(issuer, "https://"), "/")
	doc, err := json.Marshal(policyDocument{Version: policyVersion, Statement: []policyStatement{{
		Sid:       "ForgeServiceAccount",
		Effect:    allow,
		Principal: map[string]string{"Federated": providerARN},
		Action:    []string{"sts:AssumeRoleWithWebIdentity"},
		Condition: map[string]any{"StringEquals": map[string]string{
			host + ":sub": "system:serviceaccount:" + opts.Namespace + ":" + opts.ServiceAccount,
			host + ":aud": B2Audience,
		}},
	}}})
	return string(doc), err
}

// role returns the role named name, or nil. B2 IAM has ListRoles but no
// GetRole.
func (b *B2ObjectClient) role(name string) (*iamtypes.Role, error) {
	pages := iam.NewListRolesPaginator(b.iam, &iam.ListRolesInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(b.ctx)
		if err != nil {
			return nil, err
		}
		for i := range page.Roles {
			if aws.ToString(page.Roles[i].RoleName) == name {
				return &page.Roles[i], nil
			}
		}
	}
	return nil, nil
}

// EnsureRole makes the role Gitea's ServiceAccount assumes through B2's STS,
// trusting the cluster's OIDC issuer, with an inline policy granting the
// bucket. B2 IAM can't change a role's trust, so a role trusting something
// else is made again.
func (b *B2ObjectClient) EnsureRole(opts *RoleOpts) (string, error) {
	if opts.RoleARN != "" {
		return opts.RoleARN, nil
	}
	if opts.OIDCIssuer == "" {
		return "", errors.New("webIdentity needs the cluster's OIDC issuer, which the operator could not detect")
	}
	provider, err := b.oidcProvider(opts.OIDCIssuer)
	if err != nil {
		return "", err
	}
	trust, err := b2TrustPolicy(provider, opts.OIDCIssuer, opts)
	if err != nil {
		return "", err
	}
	role, err := b.role(opts.Name)
	if err != nil {
		return "", err
	}
	if role != nil && !samePolicyDocument(aws.ToString(role.AssumeRolePolicyDocument), trust) {
		if err := b.DeleteRole(opts); err != nil {
			return "", err
		}
		role = nil
	}
	arn := ""
	if role == nil {
		out, err := b.iam.CreateRole(b.ctx, &iam.CreateRoleInput{RoleName: &opts.Name, AssumeRolePolicyDocument: &trust})
		if err != nil {
			return "", err
		}
		arn = aws.ToString(out.Role.Arn)
	} else {
		arn = aws.ToString(role.Arn)
	}
	access, err := bucketAccess(opts.Bucket, "")
	if err != nil {
		return "", err
	}
	if err := b.putPolicy(Principal{Role: opts.Name}, b2BucketPolicyName, access); err != nil {
		return "", err
	}
	return arn, nil
}

// DeleteRole deletes the role the operator made, after its inline policies,
// which B2 requires. A role the user supplied is theirs.
func (b *B2ObjectClient) DeleteRole(opts *RoleOpts) error {
	if opts.RoleARN != "" {
		return nil
	}
	policies, err := b.iam.ListRolePolicies(b.ctx, &iam.ListRolePoliciesInput{RoleName: &opts.Name})
	if isIAMMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, name := range policies.PolicyNames {
		if err := b.deletePolicy(Principal{Role: opts.Name}, name); err != nil {
			return err
		}
	}
	_, err = b.iam.DeleteRole(b.ctx, &iam.DeleteRoleInput{RoleName: &opts.Name})
	if isIAMMissing(err) {
		return nil
	}
	return err
}

func (b *B2ObjectClient) GrantBackup(who Principal, bucket string) error {
	doc, err := backupAccess(bucket, "")
	if err != nil {
		return err
	}
	return b.putPolicy(who, roleBackupPolicyName, doc)
}

func (b *B2ObjectClient) RevokeBackup(who Principal, _ string) error {
	return b.deletePolicy(who, roleBackupPolicyName)
}

func (b *B2ObjectClient) GrantRestore(who Principal, bucket string) error {
	doc, err := restoreAccess(bucket, "")
	if err != nil {
		return err
	}
	return b.putPolicy(who, roleRestorePolicyName, doc)
}

func (b *B2ObjectClient) RevokeRestore(who Principal, _ string) error {
	return b.deletePolicy(who, roleRestorePolicyName)
}

func (b *B2ObjectClient) DeletePrefix(bucket, prefix string) error {
	return deletePrefix(b.ctx, b.svc, bucket, prefix)
}
