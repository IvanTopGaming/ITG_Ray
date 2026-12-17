package datastore

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/itg-team/itg-ray/internal/config"
)

const journalName = ".subscription-undo.json"

var files = [...]string{"subscriptions.json", "servers.json", "rules.json"}

func Transaction(dir string, fn func() error) error {
	if dir == "" {
		return fn()
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	before := make(map[string][]byte, len(files))
	for _, name := range files {
		raw, err := root.ReadFile(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		before[name] = raw
	}
	raw, err := json.Marshal(before)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, journalName)
	if err := config.WriteAtomic(path, raw, 0600); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return errors.Join(err, recoverJournal(dir))
	}
	if err := root.Remove(journalName); err != nil {
		return errors.Join(err, recoverJournal(dir))
	}
	return nil
}

func recoverJournal(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(journalName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var before map[string][]byte
	if err := json.Unmarshal(raw, &before); err != nil {
		return err
	}
	for _, name := range files {
		if _, ok := before[name]; !ok {
			return errors.New("incomplete subscription journal")
		}
	}
	for _, name := range files {
		dest := filepath.Join(dir, name)
		b := before[name]
		if b == nil {
			if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if current, err := root.ReadFile(name); err == nil && bytes.Equal(current, b) {
			continue
		}
		if err := config.WriteAtomic(dest, b, 0600); err != nil {
			return err
		}
	}
	return root.Remove(journalName)
}
