package backup

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// s3PartSize is the part size of uploads of unknown size, which minio-go
// buffers in memory one part at a time. Its default, for objects of up to
// 5 TiB, would buffer over 500 MiB; this allows parts of up to 320 GiB.
const s3PartSize = 32 << 20

// OpenS3 opens a backup in an S3-compatible bucket with src's own key,
// src.AccessKey and src.SecretKey, rather than the forge's object storage
// settings: offsite backups are in another provider than the forge's, which
// its credentials can't reach. src.Endpoint is the host, with an http://
// prefix for plain HTTP.
func OpenS3(ctx context.Context, src Source) (Store, error) {
	if src.Endpoint == "" || src.AccessKey == "" || src.SecretKey == "" {
		return nil, errors.New("an s3 backup with its own key needs an endpoint and the key")
	}
	host, secure := src.Endpoint, true
	if after, ok := strings.CutPrefix(host, "http://"); ok {
		host, secure = after, false
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/")
	c, err := minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(src.AccessKey, src.SecretKey, ""),
		Secure:       secure,
		Region:       src.Region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, err
	}
	return &s3Store{ctx: ctx, c: c, bucket: src.Bucket, prefix: src.Path}, nil
}

// s3Store is a Store in a bucket, under prefix.
type s3Store struct {
	ctx    context.Context
	c      *minio.Client
	bucket string
	prefix string
}

func (s *s3Store) Iterate(fn func(path string, size int64, r io.Reader) error) error {
	for obj := range s.c.ListObjects(s.ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix, Recursive: true}) {
		if obj.Err != nil {
			return obj.Err
		}
		r, err := s.c.GetObject(s.ctx, s.bucket, obj.Key, minio.GetObjectOptions{})
		if err != nil {
			return err
		}
		err = fn(strings.TrimPrefix(obj.Key, s.prefix), obj.Size, r)
		_ = r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *s3Store) Save(path string, r io.Reader, size int64) (int64, error) {
	info, err := s.c.PutObject(s.ctx, s.bucket, s.prefix+path, r, size, minio.PutObjectOptions{PartSize: s3PartSize})
	return info.Size, err
}

func (s *s3Store) Open(path string) (io.ReadCloser, error) {
	r, err := s.c.GetObject(s.ctx, s.bucket, s.prefix+path, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	// GetObject is lazy: Stat reports a missing object now.
	if _, err := r.Stat(); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}
