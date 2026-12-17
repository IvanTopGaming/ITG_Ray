package datastore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"time"
)

func lock(ctx context.Context, dir, name string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	release := func() { _ = f.Close() }
	for {
		acquired, err := tryLock(f)
		if err != nil {
			release()
			return nil, err
		}
		if acquired {
			return release, nil
		}
		select {
		case <-ctx.Done():
			release()
			return nil, fmt.Errorf("waiting for store lock: %w", ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func LockSource(ctx context.Context, dir, id string) (func(), error) {
	if id == "" {
		return nil, errors.New("empty subscription id")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return lock(ctx, dir, fmt.Sprintf(".sync-%x.lock", sha256.Sum256([]byte(id))))
}

func Acquire(ctx context.Context, dir string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := lock(ctx, dir, ".store.lock")
	if err != nil {
		return nil, err
	}
	if dir != "" {
		if err := recoverJournal(dir); err != nil {
			release()
			return nil, fmt.Errorf("recover data files: %w", err)
		}
	}
	return release, nil
}
