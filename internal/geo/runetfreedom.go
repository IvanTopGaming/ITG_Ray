package geo

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"strings"
)

const runetfreedomZipURL = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/sing-box.zip"

func runetfreedomZipEntry(tag string) string {
	if strings.HasPrefix(tag, "geoip-") {
		return "rule-set-geoip/" + tag + ".srs"
	}
	return "rule-set-geosite/" + tag + ".srs"
}

func (m *Manager) fetchRunetfreedom(ctx context.Context, b *downloadBatch, tags []string) error {
	url := runetfreedomZipURL
	if m.zipURLOverride != "" {
		url = m.zipURLOverride
	}
	resp, err := m.get(ctx, url, maxArchiveBytes)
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
