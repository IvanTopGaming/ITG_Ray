package geo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/datastore"
)

type Source struct {
	Preset    string
	CustomURL string
}

const (
	PresetRunetfreedom = "runetfreedom"
	PresetSagerNet     = "sagernet"
	PresetCustom       = "custom"

	DefaultSagerNetBase = "https://raw.githubusercontent.com/SagerNet"

	fetchTimeout    = 3 * time.Minute
	maxArchiveBytes = 256 << 20
	maxFileBytes    = 64 << 20
	maxBatchBytes   = 256 << 20
)

var validTag = regexp.MustCompile(`^(geoip|geosite)-[a-zA-Z0-9_@.!+-]{1,190}$`)

func ValidTag(tag string) bool {
	return validTag.MatchString(tag) && !strings.Contains(tag, "..")
}

// BaseTags is the default geo rule-set collection "Update Databases" always
// fetches, independent of the user's routing rules. RU-focused to match the
// censorship-bypass use case.
var BaseTags = []string{
	"geosite-ru",
	"geoip-ru",
	"geosite-ru-blocked",
	"geosite-category-ads-all",
}

type Manager struct {
	DataDir        string
	Client         *http.Client
	Progress       func(done, total int64)
	zipURLOverride string
}

func NewManager(dataDir string, progress func(done, total int64)) *Manager {
	return &Manager{DataDir: dataDir, Client: &http.Client{}, Progress: progress}
}

func (m *Manager) client() *http.Client {
	if m.Client != nil {
		return m.Client
	}
	return http.DefaultClient
}

func (m *Manager) report(done, total int64) {
	if m.Progress != nil {
		m.Progress(done, total)
	}
}

func sourceNames(tag string) []string {
	if strings.HasPrefix(tag, "geosite-") && !strings.HasPrefix(tag, "geosite-category-") {
		return []string{tag, "geosite-category-" + strings.TrimPrefix(tag, "geosite-")}
	}
	return []string{tag}
}

func readIndex(root *os.Root) (map[string]string, error) {
	var index map[string]string
	raw, err := root.ReadFile("current.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, err
	}
	return index, nil
}

func verifiedSize(ctx context.Context, root *os.Root, sum string) (int64, bool) {
	if len(sum) != 64 || ctx.Err() != nil {
		return 0, false
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return 0, false
	}
	f, err := root.Open(sum + ".srs")
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := copyLimited(ctx, h, f, maxFileBytes, nil)
	return n, err == nil && n > 0 && hex.EncodeToString(h.Sum(nil)) == sum
}

func readSnapshot(ctx context.Context, root *os.Root, tags []string) map[string]string {
	index, err := readIndex(root)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(tags))
	var total int64
	for _, tag := range tags {
		sum := index[tag]
		n, ok := verifiedSize(ctx, root, sum)
		total += n
		if !ok || total > maxBatchBytes {
			return nil
		}
		out[tag] = filepath.Join(root.Name(), sum+".srs")
	}
	return out
}

func (m *Manager) Resolve(ctx context.Context, src Source, tags []string) (map[string]string, error) {
	return m.fetch(ctx, src, tags, false)
}

func (m *Manager) Refresh(ctx context.Context, src Source, tags []string) error {
	_, err := m.fetch(ctx, src, tags, true)
	return err
}

func (m *Manager) fetch(ctx context.Context, src Source, tags []string, force bool) (map[string]string, error) {
	if len(tags) == 0 {
		return map[string]string{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	if len(tags) > 4096 {
		return nil, errors.New("geo: too many rule sets")
	}
	seen := map[string]bool{}
	unique := make([]string, 0, len(tags))
	for _, tag := range tags {
		if !ValidTag(tag) {
			return nil, fmt.Errorf("geo: invalid tag %q", tag)
		}
		if !seen[tag] {
			unique = append(unique, tag)
			seen[tag] = true
		}
	}
	tags = unique
	dir, base, err := m.sourceDir(src)
	if err != nil {
		return nil, err
	}
	return m.download(ctx, dir, base, tags, force)
}

func (m *Manager) sourceDir(src Source) (string, string, error) {
	preset, base := PresetRunetfreedom, ""
	switch src.Preset {
	case PresetSagerNet:
		preset, base = PresetSagerNet, DefaultSagerNetBase
	case PresetCustom:
		base = strings.TrimRight(src.CustomURL, "/")
		u, err := url.Parse(base)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
			return "", "", errors.New("geo: invalid custom source URL")
		}
		preset = filepath.Join(PresetCustom, fmt.Sprintf("%x", sha256.Sum256([]byte(base))))
	case PresetRunetfreedom, "":
	default:
		return "", "", errors.New("geo: unknown source preset")
	}
	return filepath.Join(m.DataDir, "geo", preset), base, nil
}

func (m *Manager) CurrentPaths(src Source, tags []string) (map[string]string, error) {
	out := make(map[string]string, len(tags))
	if len(tags) == 0 {
		return out, nil
	}
	dir, _, err := m.sourceDir(src)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	index, err := readIndex(root)
	if err != nil {
		return nil, err
	}
	for _, tag := range tags {
		sum := index[tag]
		if _, err := hex.DecodeString(sum); len(sum) != 64 || err != nil {
			return nil, fmt.Errorf("geo: missing or invalid checksum for %s", tag)
		}
		out[tag] = filepath.Join(dir, sum+".srs")
	}
	return out, nil
}

func (m *Manager) download(ctx context.Context, dir, base string, tags []string, force bool) (map[string]string, error) {
	release, err := datastore.LockSource(ctx, dir, "geo")
	if err != nil {
		return nil, err
	}
	defer release()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if !force {
		if cached := readSnapshot(ctx, root, tags); cached != nil {
			m.report(int64(len(tags)), int64(len(tags)))
			return cached, nil
		}
	}
	stage, err := os.MkdirTemp(dir, ".download-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	dest, err := root.OpenRoot(filepath.Base(stage))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dest.Close() }()
	batch := &downloadBatch{stage: dest, remaining: maxBatchBytes, index: make(map[string]string)}
	if base == "" {
		err = m.fetchRunetfreedom(ctx, batch, tags)
	} else {
		err = m.fetchDirect(ctx, batch, base, tags)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(tags))
	for _, tag := range tags {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sum := batch.index[tag]
		if _, ok := verifiedSize(ctx, root, sum); !ok {
			if err := root.Rename(filepath.Join(filepath.Base(stage), tag+".srs"), sum+".srs"); err != nil {
				return nil, err
			}
		}
		out[tag] = filepath.Join(dir, sum+".srs")
	}
	raw, err := json.Marshal(batch.index)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := config.WriteAtomic(filepath.Join(dir, "current.json"), raw, 0600); err != nil {
		return nil, err
	}
	return out, nil
}
