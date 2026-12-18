package geo

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	runetfreedomRepo     = "runetfreedom/russia-v2ray-rules-dat"
	runetfreedomReleases = "https://github.com/" + runetfreedomRepo + "/releases/"
	runetfreedomZipURL   = runetfreedomReleases + "latest/download/sing-box.zip"
)

func (m *Manager) recentRunetfreedomZip(ctx context.Context) (*http.Response, error) {
	const limit = 1 << 20
	resp, err := m.get(ctx, "https://api.github.com/repos/"+runetfreedomRepo+"/releases?per_page=5", limit)
	if err != nil {
		return nil, fmt.Errorf("list Runetfreedom releases: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var releases []struct {
		Tag        string `json:"tag_name"`
		Draft      bool
		Prerelease bool
		Assets     []struct{ Name, State string }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("parse Runetfreedom releases: %w", err)
	}
	for _, release := range releases {
		if release.Draft || release.Prerelease || release.Tag == "" || release.Tag == "." || release.Tag == ".." {
			continue
		}
		for _, asset := range release.Assets {
			if asset.Name != "sing-box.zip" || asset.State != "uploaded" {
				continue
			}
			address := runetfreedomReleases + "download/" + url.PathEscape(release.Tag) + "/sing-box.zip"
			archive, err := m.get(ctx, address, maxArchiveBytes)
			if !errors.Is(err, os.ErrNotExist) {
				return archive, err
			}
			break
		}
	}
	return nil, errors.New("sing-box.zip unavailable in recent Runetfreedom releases (HTTP 404)")
}

func runetfreedomZipEntry(tag string) string {
	if strings.HasPrefix(tag, "geoip-") {
		return "rule-set-geoip/" + tag + ".srs"
	}
	return "rule-set-geosite/" + tag + ".srs"
}

func (m *Manager) fetchRunetfreedom(ctx context.Context, b *downloadBatch, tags []string) error {
	address := runetfreedomZipURL
	if m.zipURLOverride != "" {
		address = m.zipURLOverride
	}
	resp, err := m.get(ctx, address, maxArchiveBytes)
	if errors.Is(err, os.ErrNotExist) && address == runetfreedomZipURL {
		resp, err = m.recentRunetfreedomZip(ctx)
	}
	if err != nil {
		return fmt.Errorf("geo zip: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	file, err := b.stage.Create("download.zip")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	size, err := copyLimited(ctx, file, resp.Body, maxArchiveBytes, func(n int64) { m.report(n, resp.ContentLength) })
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(file, size)
	if err != nil {
		return fmt.Errorf("geo zip: %w", err)
	}
	if len(zr.File) > 65536 {
		return errors.New("too many entries in geo archive")
	}
	index := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		index[f.Name] = f
	}
	for _, tag := range tags {
		var f *zip.File
		for _, name := range sourceNames(tag) {
			if f = index[runetfreedomZipEntry(name)]; f != nil {
				break
			}
		}
		if f == nil {
			return fmt.Errorf("geo zip: missing %s", tag)
		}
		if b.remaining < 0 || f.UncompressedSize64 > maxFileBytes || f.UncompressedSize64 > uint64(b.remaining) {
			return fmt.Errorf("geo zip: %s exceeds size limit", tag)
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = b.add(ctx, tag, rc)
		_ = rc.Close()
		if err != nil {
			return fmt.Errorf("geo zip: %s: %w", tag, err)
		}
	}
	return nil
}
