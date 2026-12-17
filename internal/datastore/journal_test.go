package datastore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInterprocessLockAndRecovery(t *testing.T) {
	const key = "ITGRAY_STORE_TEST_CHILD"
	if os.Getenv(key) == "1" {
		const dir = "."
		require.FileExists(t, ".store-test")
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		release, err := Acquire(ctx, dir)
		if os.Getenv("ITGRAY_STORE_TEST_BUSY") == "1" {
			require.ErrorIs(t, err, context.DeadlineExceeded)
			return
		}
		require.NoError(t, err)
		defer release()
		err = Transaction(dir, func() error {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "servers.json"), []byte("interrupted"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "rules.json"), []byte("new"), 0600))
			os.Exit(33)
			return nil
		})
		t.Fatalf("unexpected return from transaction: %v", err)
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".store-test"), nil, 0600))
	path := filepath.Join(dir, "servers.json")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	child := func(busy string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterprocessLockAndRecovery$")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), key+"=1", "ITGRAY_STORE_TEST_BUSY="+busy)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	release, err := Acquire(t.Context(), dir)
	require.NoError(t, err)
	err = child("1")
	release()
	require.NoError(t, err)
	var exit *exec.ExitError
	require.ErrorAs(t, child("0"), &exit)
	require.Equal(t, 33, exit.ExitCode())
	require.FileExists(t, filepath.Join(dir, journalName))
	release, err = Acquire(t.Context(), dir)
	require.NoError(t, err)
	defer release()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
	require.NoFileExists(t, filepath.Join(dir, "rules.json"))
	require.NoFileExists(t, filepath.Join(dir, journalName))
}

func TestSerializedTransactionAndRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	created := filepath.Join(dir, "rules.json")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	release, err := Acquire(t.Context(), dir)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = Acquire(ctx, dir)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	change := func() error {
		require.NoError(t, os.WriteFile(path, []byte("updated"), 0600))
		require.NoError(t, os.WriteFile(created, []byte("new"), 0600))
		return errors.New("write interrupted")
	}
	check := func() {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "original", string(b))
		require.NoFileExists(t, created)
		require.NoFileExists(t, filepath.Join(dir, journalName))
	}
	require.ErrorContains(t, Transaction(dir, change), "interrupted")
	check()
	require.Panics(t, func() {
		_ = Transaction(dir, func() error { panic(change()) })
	})
	release()
	release, err = Acquire(t.Context(), dir)
	require.NoError(t, err)
	defer release()
	check()
}
