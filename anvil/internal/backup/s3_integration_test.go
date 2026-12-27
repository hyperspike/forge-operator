//go:build integration

package backup

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestS3Store writes, lists and reads a backup in Moto with a key of the
// bucket's own, as anvil does offsite, in parts larger than one upload part.
func TestS3Store(t *testing.T) {
	ctx := context.Background()
	image := os.Getenv("MOTO_IMAGE")
	if image == "" {
		image = "motoserver/moto:5.1.20"
	}
	moto, err := testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts("5000/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/moto-api/").WithPort("5000/tcp")),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(moto) })
	endpoint, err := moto.PortEndpoint(ctx, "5000/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := minio.New(strings.TrimPrefix(endpoint, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4("test", "test", ""), BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.MakeBucket(ctx, "offsite", minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenS3(ctx, Source{Endpoint: endpoint, Bucket: "offsite"}); err == nil {
		t.Fatal("opened without a key")
	}
	store, err := OpenS3(ctx, Source{
		Endpoint: endpoint, Region: "us-east-1", Bucket: "offsite", Path: "nightly/",
		AccessKey: "test", SecretKey: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"manifest.json": `{"format":1}`, "parts/db.sql.zst": strings.Repeat("x", s3PartSize+1<<20)}
	for name, body := range files {
		n, err := store.Save(name, strings.NewReader(body), -1)
		if err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
		if n != int64(len(body)) {
			t.Errorf("save %s wrote %d bytes, want %d", name, n, len(body))
		}
	}

	r, err := store.Open("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || string(got) != files["manifest.json"] {
		t.Fatalf("open manifest.json = %q, %v", got, err)
	}

	seen := map[string]int64{}
	if err := store.Iterate(func(path string, size int64, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if int64(len(b)) != size {
			t.Errorf("%s: read %d bytes of %d", path, len(b), size)
		}
		seen[path] = size
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(files) {
		t.Fatalf("iterated %v, want %d files", seen, len(files))
	}
	for name, body := range files {
		if seen[name] != int64(len(body)) {
			t.Errorf("iterated %s with size %d, want %d", name, seen[name], len(body))
		}
	}
	if _, err := store.Open("missing"); err == nil {
		t.Error("opened a file that isn't there")
	}
}
