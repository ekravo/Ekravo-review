package repocontext

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var errTooLarge = errors.New("context: archive exceeds size limit")

const (
	// hardMaxUncompressed is the absolute ceiling on bytes one archive may
	// expand to, regardless of options.
	hardMaxUncompressed = 2 << 30
	// uncompressedFactor bounds expansion relative to the compressed download
	// cap so a highly compressible repository cannot exhaust the disk.
	uncompressedFactor = 4
	// copyBufBytes is the copy chunk size used while extracting entries.
	copyBufBytes = 32 << 10
)

// limitWriter fails once more than max bytes have been written through it.
type limitWriter struct {
	w   io.Writer
	n   int64
	max int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.max {
		return 0, errTooLarge
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

// ctxReader aborts a copy as soon as the context is cancelled, which keeps a
// slow archive from outliving the review timeout.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// uncompressedLimit is the total number of bytes one tarball may extract to.
func uncompressedLimit(opts Options) int64 {
	maxBytes := int64(opts.MaxRepoMB) * 1024 * 1024
	if maxBytes <= 0 {
		maxBytes = 200 << 20
	}
	limit := maxBytes * uncompressedFactor
	if limit <= 0 || limit > hardMaxUncompressed {
		limit = hardMaxUncompressed
	}
	return limit
}

func fetchTarball(ctx context.Context, src Source, repo, ref, dir string, opts Options) error {
	if src == nil {
		return errors.New("context: no GitHub source")
	}
	if err := validateRef(ref); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".download-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	maxBytes := int64(opts.MaxRepoMB) * 1024 * 1024
	if maxBytes <= 0 {
		maxBytes = 200 << 20
	}
	lw := &limitWriter{w: tmp, max: maxBytes}
	if err := src.Tarball(ctx, repo, ref, lw); err != nil {
		return fmt.Errorf("download tarball: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}

	gz, err := gzip.NewReader(tmp)
	if err != nil {
		return fmt.Errorf("gunzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	maxFile := int64(opts.MaxFileKB) * 1024
	if maxFile <= 0 {
		maxFile = 512 << 10
	}
	maxTotal := uncompressedLimit(opts)
	var extracted int64
	files := 0
	buf := make([]byte, copyBufBytes)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tarball: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if files >= maxIndexFiles {
			break
		}
		name := archivePath(hdr.Name)
		if name == "" {
			continue
		}
		if skipDir(path.Base(path.Dir(name))) || skipFile(name, path.Base(name), opts.MaxFileKB) {
			continue
		}
		if hdr.Size <= 0 || hdr.Size > maxFile {
			continue
		}
		// The declared size is checked before anything is written, so a bomb
		// is rejected without touching the disk.
		if extracted+hdr.Size > maxTotal {
			return fmt.Errorf("extract %s: %w (declared %d bytes, limit %d bytes)",
				name, errTooLarge, extracted+hdr.Size, maxTotal)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if !within(dir, target) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		n, cerr := io.CopyBuffer(f, io.LimitReader(ctxReader{ctx: ctx, r: tr}, hdr.Size), buf)
		if closeErr := f.Close(); cerr == nil {
			cerr = closeErr
		}
		if cerr != nil {
			return fmt.Errorf("extract %s: %w", name, cerr)
		}
		if n != hdr.Size {
			return fmt.Errorf("extract %s: truncated entry: got %d of %d bytes", name, n, hdr.Size)
		}
		extracted += n
		files++
	}
	if files == 0 {
		return errors.New("context: tarball contained no source files")
	}
	return nil
}

// archivePath normalizes a tar entry name and returns the path relative to the
// archive root. It returns "" for absolute names, names containing "..", and
// anything else that could escape the extraction directory.
func archivePath(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || strings.HasPrefix(name, "/") {
		return ""
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return ""
		}
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
		return ""
	}
	// GitHub tarballs put everything under <owner>-<repo>-<sha>/.
	if i := strings.IndexByte(clean, '/'); i > 0 {
		clean = clean[i+1:]
	}
	clean = path.Clean(clean)
	if clean == "." || clean == ".." || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

func within(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}
