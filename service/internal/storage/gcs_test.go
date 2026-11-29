// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGCSBucket is an in-memory bucket behaving like GCS: a missing
// object is ErrNotFound, list is by key prefix.
type fakeGCSBucket struct {
	mu      sync.Mutex
	objs    map[string][]byte
	listErr error
	keys    []string
}

func (f *fakeGCSBucket) Write(_ context.Context, key string, body io.Reader) (int64, error) {
	b, err := io.ReadAll(body)
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[key] = b
	f.keys = append(f.keys, key)
	return int64(len(b)), nil
}

func (f *fakeGCSBucket) Read(_ context.Context, key string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objs[key]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeGCSBucket) List(_ context.Context, prefix string) ([]StoredObject, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []StoredObject{}
	for k := range f.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, StoredObject{Path: k, ModifiedAt: time.Unix(1, 0)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (f *fakeGCSBucket) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objs[key]; !ok {
		return ErrNotFound
	}
	delete(f.objs, key)
	return nil
}

func TestGCSStore_RoundTrip(t *testing.T) {
	fake := &fakeGCSBucket{objs: map[string][]byte{}}
	var s Store = newGCSStoreWith("b", fake)
	ctx := context.Background()

	n, err := s.Put(ctx, "/_meta/services/a.json", strings.NewReader("hello"))
	if err != nil || n != 5 {
		t.Fatalf("Put = %d, %v", n, err)
	}
	if fake.keys[0] != "_meta/services/a.json" {
		t.Fatalf("leading slash must be trimmed from the object key, got %q", fake.keys[0])
	}
	rc, err := s.Get(ctx, "_meta/services/a.json")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != "hello" {
		t.Fatalf("Get body = %q", b)
	}
	if _, err := s.Put(ctx, "_meta/health/x.json", strings.NewReader("{}")); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx, "/_meta/services/")
	if err != nil || len(list) != 1 || list[0].Path != "_meta/services/a.json" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if err := s.Delete(ctx, "_meta/services/a.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "_meta/services/a.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
	}
}

func TestGCSStore_MissingAndFailures(t *testing.T) {
	boom := errors.New("permission denied")
	s := newGCSStoreWith("b", &fakeGCSBucket{objs: map[string][]byte{}, listErr: boom})
	ctx := context.Background()

	if _, err := s.Get(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("missing object must be the ErrNotFound sentinel itself, got %v", err)
	}
	if err := s.Delete(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("Delete missing = %v, want ErrNotFound", err)
	}
	if _, err := s.List(ctx, "x/"); !errors.Is(err, boom) || errors.Is(err, ErrNotFound) {
		t.Fatalf("a backend failure must surface, not read as empty or missing; got %v", err)
	}
	if _, err := s.Presign(ctx, "x", time.Minute); err == nil {
		t.Fatal("Presign must refuse rather than return an unsigned URL")
	}
	if _, err := NewGCSStore(ctx, GCSConfig{}); err == nil {
		t.Fatal("empty bucket must be refused before any client is built")
	}
}
