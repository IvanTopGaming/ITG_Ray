package sysproxy

import (
	"errors"
	"fmt"
)

type proxyValue struct {
	Type   uint32
	Text   string
	Number uint32
}

var proxyNames = [...]string{"ProxyServer", "ProxyOverride", "ProxyEnable"}

type proxyJournal struct {
	Before  [3]proxyValue
	Applied [3]proxyValue
	Pending int
}

type proxyStore interface {
	read(string) (proxyValue, error)
	write(string, proxyValue) error
	save(*proxyJournal) error
}

func restoreProxy(store proxyStore, j *proxyJournal) error {
	if j == nil {
		return nil
	}
	if j.Pending < 0 || j.Pending > len(proxyNames) {
		return errors.New("sysproxy: invalid restore journal")
	}
	for j.Pending > 0 {
		i := j.Pending - 1
		name := proxyNames[i]
		current, err := store.read(name)
		if err != nil {
			return err
		}
		owned := current == j.Applied[i]
		if name == "ProxyEnable" && owned {
			server, err := store.read("ProxyServer")
			if err != nil {
				return err
			}
			owned = server == j.Applied[0]
		}
		if owned && current != j.Before[i] {
			if err := store.write(name, j.Before[i]); err != nil {
				return fmt.Errorf("restore %s: %w", name, err)
			}
			if got, err := store.read(name); err != nil {
				return err
			} else if got != j.Before[i] {
				return fmt.Errorf("restore %s: verification failed", name)
			}
		}
		j.Pending--
		if err := store.save(j); err != nil {
			return err
		}
	}
	return store.save(nil)
}

func setOrResumeProxy(store proxyStore, previous *proxyJournal, target [3]proxyValue) error {
	if previous == nil {
		return applyProxy(store, target)
	}
	if previous.Applied != target {
		return errors.New("sysproxy: disconnect the previous proxy before changing its settings")
	}
	return verifyProxy(store, previous)
}

func verifyProxy(store proxyStore, j *proxyJournal) error {
	if j == nil || j.Pending != len(proxyNames) {
		return errors.New("sysproxy: previous proxy setup is incomplete")
	}
	for i, name := range proxyNames {
		current, err := store.read(name)
		if err != nil {
			return err
		}
		if current != j.Applied[i] {
			return fmt.Errorf("resume %s: proxy settings changed externally", name)
		}
	}
	return nil
}

func applyProxy(store proxyStore, target [3]proxyValue) (err error) {
	j := &proxyJournal{Applied: target}
	for i, name := range proxyNames {
		j.Before[i], err = store.read(name)
		if err != nil {
			return err
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, restoreProxy(store, j))
		}
	}()
	for i, name := range proxyNames {
		current, err := store.read(name)
		if err != nil {
			return err
		}
		if current != j.Before[i] {
			return fmt.Errorf("set %s: proxy settings changed externally", name)
		}
		j.Pending = i + 1
		if err := store.save(j); err != nil {
			j.Pending--
			return err
		}
		if err := store.write(name, target[i]); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
		if got, err := store.read(name); err != nil {
			return err
		} else if got != target[i] {
			return fmt.Errorf("set %s: verification failed", name)
		}
	}
	return nil
}
