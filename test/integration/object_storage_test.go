//go:build integration

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package integration

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	hclient "hyperspike.io/forge-operator/internal/client"
	"hyperspike.io/forge-operator/test/fakes"
)

// The object storage clients provision the bucket and credentials Gitea's
// objectStorage uses. A Moto server stands in for the S3-compatible store the
// minio provider talks to (MinIO no longer publishes container images, and
// that provider only uses the S3 bucket API), and checks the s3 provider
// end to end. The s3 and gcs providers are tested in detail against
// in-process fakes; see aws_test.go and gcs_test.go.
var _ = Describe("Object storage clients", Ordered, func() {
	var endpoint string

	BeforeAll(func() {
		ctx := context.Background()
		ctr, err := testcontainers.Run(ctx, envOr("MOTO_IMAGE", "motoserver/moto:5.1.20"),
			testcontainers.WithExposedPorts("5000/tcp"),
			testcontainers.WithWaitStrategy(wait.ForHTTP("/moto-api/").WithPort("5000/tcp")),
		)
		DeferCleanup(func() {
			if ctr != nil {
				_ = ctr.Terminate(context.Background())
			}
		})
		Expect(err).NotTo(HaveOccurred())
		endpoint, err = ctr.PortEndpoint(ctx, "5000/tcp", "http")
		Expect(err).NotTo(HaveOccurred())
	})

	Context("minio", func() {
		It("creates, lists and deletes a bucket", func() {
			obj, err := hclient.NewObjectClient(context.Background(), &hclient.ObjectOpts{
				CloudProvider: "minio",
				Endpoint:      strings.TrimPrefix(endpoint, "http://"),
				AccessKey:     "test",
				SecretKey:     "test",
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(obj.Provider()).To(Equal("minio"))
			Expect(obj.CreateBucket("gitea-minio")).To(Succeed())
			Expect(obj.ListBuckets()).To(ContainElement("gitea-minio"))
			Expect(obj.DeleteBucket("gitea-minio")).To(Succeed())
			Expect(obj.ListBuckets()).NotTo(ContainElement("gitea-minio"))
		})
	})

	// Moto stands in for the Ceph gateway a rook bucket is on: the client
	// uses only the S3 calls its owner may make.
	Context("rook gateway", func() {
		It("secures a bucket and keeps each user's grant in its policy", func() {
			ctx := context.Background()
			opts := hclient.RGWOpts{
				Endpoint: strings.TrimPrefix(endpoint, "http://"), Region: "us-east-1",
				AccessKey: "test", SecretKey: "test",
			}
			svc := s3.New(s3.Options{
				Region: "us-east-1", BaseEndpoint: aws.String(opts.URL()), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			})
			bucket := "forge-operator-backup-rook"
			_, err := svc.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())

			rgw := hclient.NewRGW(ctx, opts)
			Expect(rgw.Owner()).NotTo(BeEmpty())
			Expect(rgw.Secure(bucket)).To(Succeed())
			v, err := svc.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(v.Status).To(Equal(s3types.BucketVersioningStatusEnabled))
			lc, err := svc.GetBucketLifecycleConfiguration(ctx,
				&s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(lc.Rules).To(HaveLen(2))

			policy := func() string {
				GinkgoHelper()
				out, err := svc.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String(bucket)})
				Expect(err).NotTo(HaveOccurred())
				return aws.ToString(out.Policy)
			}
			Expect(rgw.Grant(bucket, "obc-git", hclient.RGWBackup)).To(Succeed())
			Expect(rgw.Grant(bucket, "obc-restored", hclient.RGWRestore)).To(Succeed())
			Expect(policy()).To(And(ContainSubstring("user/obc-git"), ContainSubstring("user/obc-restored")))
			Expect(rgw.Grant(bucket, "obc-git", hclient.RGWBackup)).To(Succeed(), "granting again replaces the grant")
			Expect(strings.Count(policy(), "user/obc-git")).To(Equal(2), "one list and one write statement")

			Expect(rgw.Grant(bucket, "obc-restored", hclient.RGWNone)).To(Succeed())
			Expect(policy()).To(And(ContainSubstring("user/obc-git"), Not(ContainSubstring("obc-restored"))))
			Expect(rgw.Grant(bucket, "obc-git", hclient.RGWNone)).To(Succeed())
			_, err = svc.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String(bucket)})
			Expect(err).To(MatchError(ContainSubstring("NoSuchBucketPolicy")), "the last grant's removal removes the policy")
			Expect(rgw.Grant("no-such-bucket", "obc-git", hclient.RGWNone)).To(Succeed())

			for _, key := range []string{"b1/database.sql.gz", "b1/manifest.json", "b2/manifest.json"} {
				_, err := svc.PutObject(ctx, &s3.PutObjectInput{
					Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader("x"),
				})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(rgw.DeletePrefix(bucket, "b1/")).To(Succeed())
			list, err := svc.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(list.Contents).To(ConsistOf(HaveField("Key", HaveValue(Equal("b2/manifest.json")))))
		})
	})

	Context("b2", func() {
		It("makes an encrypted bucket, a user with inline grants and a web identity role", func() {
			ctx := context.Background()
			GinkgoT().Setenv("B2_ACCESS_KEY_ID", "test")
			GinkgoT().Setenv("B2_SECRET_ACCESS_KEY", "test")
			saved := hclient.B2
			hclient.B2 = hclient.B2Settings{IAMEndpoint: endpoint, STSEndpoint: endpoint, S3Endpoint: endpoint}
			DeferCleanup(func() { hclient.B2 = saved })

			const region, bucket, user = "us-west-004", "forge-operator-b2-it", "forge-operator-b2-it"
			c, err := hclient.NewObjectClient(ctx, &hclient.ObjectOpts{CloudProvider: "b2", Region: region})
			Expect(err).NotTo(HaveOccurred())
			Expect(c.CreateBucket(bucket)).To(Succeed())
			Expect(c.ListBuckets()).To(ContainElement(bucket))

			svc := s3.New(s3.Options{
				Region: region, BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			})
			enc, err := svc.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(enc.ServerSideEncryptionConfiguration.Rules).To(ConsistOf(HaveField(
				"ApplyServerSideEncryptionByDefault.SSEAlgorithm", s3types.ServerSideEncryptionAes256)))
			lc, err := svc.GetBucketLifecycleConfiguration(ctx,
				&s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred())
			Expect(lc.Rules).To(HaveLen(1), "B2 refuses rules with overlapping prefixes")

			access, _, err := c.Credentials(user, bucket)
			Expect(err).NotTo(HaveOccurred())
			Expect(access).NotTo(BeEmpty())
			again, _, err := c.Credentials(user, bucket)
			Expect(err).NotTo(HaveOccurred())
			Expect(again).NotTo(Equal(access), "a new key replaces the old")

			ba := c.(hclient.BackupAccess)
			who := hclient.Principal{User: user}
			Expect(ba.GrantBackup(who, "forge-operator-backup-b2")).To(Succeed())
			Expect(ba.GrantRestore(who, "forge-operator-backup-b2")).To(Succeed())
			Expect(ba.RevokeBackup(who, "forge-operator-backup-b2")).To(Succeed())
			Expect(ba.RevokeRestore(who, "forge-operator-backup-b2")).To(Succeed())
			Expect(ba.RevokeRestore(who, "forge-operator-backup-b2")).To(Succeed(), "revoking twice")
			Expect(c.DeleteUser(user)).To(Succeed())
			Expect(c.DeleteUser(user)).To(Succeed(), "a missing user is deleted")

			wi := c.(hclient.WorkloadIdentity)
			opts := &hclient.RoleOpts{
				Name: "forge-operator-b2-it", Bucket: bucket, Namespace: "code", ServiceAccount: "forge",
				OIDCIssuer: "https://oidc.example.com/cluster",
			}
			arn, err := wi.EnsureRole(opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(arn).To(HaveSuffix(":role/forge-operator-b2-it"))
			Expect(wi.EnsureRole(opts)).To(Equal(arn), "an unchanged role is kept")
			opts.ServiceAccount = "renamed"
			Expect(wi.EnsureRole(opts)).To(HaveSuffix(":role/forge-operator-b2-it"),
				"a role trusting another account is made again")
			Expect(wi.DeleteRole(opts)).To(Succeed())
			Expect(wi.DeleteRole(opts)).To(Succeed(), "a missing role is deleted")

			Expect(c.DeleteBucket(bucket)).To(Succeed())
			Expect(c.ListBuckets()).NotTo(ContainElement(bucket))
		})
	})

	// The detailed S3 and IAM specs run against fakes.AWS (aws_test.go). This
	// one runs the client's whole lifecycle against Moto, in the operator's
	// default region, to check the fake's model against an emulator.
	Context("s3", func() {
		It("provisions and removes a bucket and its user in us-east-1", func() {
			fakes.SetAWSEnv(endpoint)
			obj, err := hclient.NewObjectClient(context.Background(),
				&hclient.ObjectOpts{CloudProvider: "s3", Region: "us-east-1"})
			Expect(err).NotTo(HaveOccurred())

			Expect(obj.CreateBucket("gitea-moto")).To(Succeed())
			Expect(obj.ListBuckets()).To(ContainElement("gitea-moto"))
			id, secret, err := obj.Credentials("gitea-moto", "gitea-moto")
			Expect(err).NotTo(HaveOccurred())
			Expect(id).NotTo(BeEmpty())
			Expect(secret).NotTo(BeEmpty())
			_, _, err = obj.Credentials("gitea-moto", "gitea-moto")
			Expect(err).NotTo(HaveOccurred())
			Expect(obj.DeleteUser("gitea-moto")).To(Succeed())
			Expect(obj.DeleteBucket("gitea-moto")).To(Succeed())
			Expect(obj.ListBuckets()).NotTo(ContainElement("gitea-moto"))
		})
	})
})
