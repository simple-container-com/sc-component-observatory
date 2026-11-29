// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// GCSConfig selects the bucket. Auth is Application Default Credentials:
// the Cloud Run / GKE service account, or gcloud ADC locally.
type GCSConfig struct {
	Bucket string
}

// gcsBucketAPI is the slice of a bucket GCSStore uses, so the store is
// testable without GCS. Implementations map a missing object to
// ErrNotFound.
type gcsBucketAPI interface {
	Write(ctx context.Context, key string, body io.Reader) (int64, error)
	Read(ctx context.Context, key string) (io.ReadCloser, error)
	List(ctx context.Context, prefix string) ([]StoredObject, error)
	Delete(ctx context.Context, key string) error
}

// GCSStore is the Store backed by one Google Cloud Storage bucket.
type GCSStore struct {
	bucket string
	api    gcsBucketAPI
	close  func() error
}

// NewGCSStore builds the client and probes the bucket with a one-object
// list, so a missing bucket or grant fails at boot. A list, not a bucket
// get: roles/storage.objectAdmin, the grant the component asks for,
// carries objects.list but not buckets.get.
func NewGCSStore(ctx context.Context, cfg GCSConfig) (*GCSStore, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("storage.NewGCSStore: Bucket is required")
	}
	client, err := gcs.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage.NewGCSStore: new client: %w", err)
	}
	s := &GCSStore{bucket: cfg.Bucket, api: &gcsBucket{h: client.Bucket(cfg.Bucket)}, close: client.Close}
	it := client.Bucket(cfg.Bucket).Objects(ctx, &gcs.Query{Prefix: ""})
	it.PageInfo().MaxSize = 1
	if _, err := it.Next(); err != nil && !errors.Is(err, iterator.Done) {
		_ = client.Close()
		return nil, fmt.Errorf("storage.NewGCSStore: list gs://%s: %w", cfg.Bucket, err)
	}
	return s, nil
}

func newGCSStoreWith(bucket string, api gcsBucketAPI) *GCSStore {
	return &GCSStore{bucket: bucket, api: api}
}

// Close releases the client.
func (s *GCSStore) Close() error {
	if s.close == nil {
		return nil
	}
	return s.close()
}

func (s *GCSStore) Put(ctx context.Context, path string, body io.Reader) (int64, error) {
	path = strings.TrimPrefix(path, "/")
	n, err := s.api.Write(ctx, path, body)
	if err != nil {
		return 0, fmt.Errorf("gcs put %q: %w", path, err)
	}
	return n, nil
}

func (s *GCSStore) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	path = strings.TrimPrefix(path, "/")
	rc, err := s.api.Read(ctx, path)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("gcs get %q: %w", path, err)
	}
	return rc, nil
}

func (s *GCSStore) List(ctx context.Context, prefix string) ([]StoredObject, error) {
	prefix = strings.TrimPrefix(prefix, "/")
	out, err := s.api.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("gcs list %q: %w", prefix, err)
	}
	return out, nil
}

// Delete returns ErrNotFound for a missing object, like FSStore.
func (s *GCSStore) Delete(ctx context.Context, path string) error {
	path = strings.TrimPrefix(path, "/")
	err := s.api.Delete(ctx, path)
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("gcs delete %q: %w", path, err)
	}
	return nil
}

// Presign is not offered: observatory serves no downloads, and signing
// under ADC needs iam.serviceAccounts.signBlob, a grant this component
// does not ask for.
func (s *GCSStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", errors.New("gcs presign: not supported by the observatory store")
}

type gcsBucket struct{ h *gcs.BucketHandle }

func (b *gcsBucket) Write(ctx context.Context, key string, body io.Reader) (int64, error) {
	w := b.h.Object(key).NewWriter(ctx)
	n, err := io.Copy(w, body)
	if err != nil {
		_ = w.Close()
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	return n, nil
}

func (b *gcsBucket) Read(ctx context.Context, key string) (io.ReadCloser, error) {
	r, err := b.h.Object(key).NewReader(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return nil, ErrNotFound
	}
	return r, err
}

func (b *gcsBucket) List(ctx context.Context, prefix string) ([]StoredObject, error) {
	it := b.h.Objects(ctx, &gcs.Query{Prefix: prefix})
	out := []StoredObject{}
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, StoredObject{Path: attrs.Name, ModifiedAt: attrs.Updated})
	}
}

func (b *gcsBucket) Delete(ctx context.Context, key string) error {
	err := b.h.Object(key).Delete(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return ErrNotFound
	}
	return err
}
