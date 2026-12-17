package geo

import (
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/sagernet/sing-box/common/srs"
)

type downloadBatch struct {
	stage     *os.Root
	remaining int64
	index     map[string]string
}

func directURL(tag, base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasPrefix(tag, "geoip-") {
		return base + "/sing-geoip/rule-set/" + tag + ".srs"
	}
	return base + "/sing-geosite/rule-set/" + tag + ".srs"
}

func (m *Manager) fetchDirect(ctx context.Context, b *downloadBatch, base string, tags []string) error {
	for i, tag := range tags {
		var err error
		for _, name := range sourceNames(tag) {
			var resp *http.Response
			resp, err = m.get(ctx, directURL(name, base), min(maxFileBytes, b.remaining))
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				break
			}
			err = b.add(ctx, tag, resp.Body)
			_ = resp.Body.Close()
			break
		}
		if err != nil {
			return fmt.Errorf("geo: %s: %w", tag, err)
		}
		m.report(int64(i+1), int64(len(tags)))
	}
	return nil
}

func (m *Manager) get(ctx context.Context, address string, limit int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("invalid request URL")
	}
	resp, err := m.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("geo download failed")
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, os.ErrNotExist
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("http %d", resp.StatusCode)
		}
		return nil, errors.New("geo download exceeds size limit")
	}
	return resp, nil
}

func copyLimited(ctx context.Context, w io.Writer, r io.Reader, limit int64, progress func(int64)) (int64, error) {
	buf := make([]byte, 64*1024)
	r = io.LimitReader(r, limit+1)
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return size, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			size += int64(n)
			if size > limit {
				return size, errors.New("geo data exceeds size limit")
			}
			if written, werr := w.Write(buf[:n]); werr != nil {
				return size, werr
			} else if written != n {
				return size, io.ErrShortWrite
			}
			if progress != nil {
				progress(size)
			}
		}
		if err == io.EOF {
			return size, nil
		}
		if err != nil {
			return size, err
		}
	}
}

func (b *downloadBatch) add(ctx context.Context, tag string, src io.Reader) error {
	f, err := b.stage.OpenFile(tag+".srs", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := copyLimited(ctx, io.MultiWriter(f, h), src, min(maxFileBytes, b.remaining), nil)
	if err != nil {
		return err
	}
	b.remaining -= n
	if _, err := f.Seek(4, io.SeekStart); err != nil {
		return err
	}
	z, err := zlib.NewReader(f)
	if err != nil {
		return errors.New("invalid SRS data")
	}
	_, err = copyLimited(ctx, io.Discard, z, 256<<20, nil)
	_ = z.Close()
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := srs.Read(f, false); err != nil {
		return errors.New("invalid SRS rule set")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	b.index[tag] = hex.EncodeToString(h.Sum(nil))
	return nil
}
